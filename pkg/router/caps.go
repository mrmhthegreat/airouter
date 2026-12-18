package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// ---- effective capabilities ------------------------------------------------------

func isGeminiProvider(p types.ProviderConfig) bool {
	return strings.Contains(p.BaseURL, "generativelanguage.googleapis.com")
}

// presetCaps is the built-in guess for models whose family is known to take
// images, PDFs and audio: Gemini chat models. Everything else is text-only until
// a person sets capabilities, or discovery finds them.
func presetCaps(p types.ProviderConfig) []string {
	m := strings.ToLower(p.Model)
	if isGeminiProvider(p) && (p.Category == "" || p.Category == types.CategoryText) && strings.HasPrefix(m, "gemini-") &&
		!strings.Contains(m, "embedding") && !strings.Contains(m, "tts") && !strings.Contains(m, "transcribe") {
		return []string{types.CapAudio, types.CapPDF, types.CapVision}
	}
	return nil
}

// nameHints are model-name patterns of families that take images. They are a guess
// for providers that cannot report capabilities: a wrong guess costs one refused
// request (the model is then ruled out for 6 hours), and a person can always set the
// real capabilities, which win over any guess.
var (
	visionName = regexp.MustCompile(`(^|[-_/:.])(vl([-_/:.]|$)|vision|llava|pixtral|minicpm-v|moondream|internvl|gpt-4o|gpt-4\.1|gpt-4-turbo|gpt-5|llama-4|claude-(3|sonnet|opus|haiku))`)
	audioName  = regexp.MustCompile(`(gpt-4o-audio|gpt-audio|voxtral|qwen2-audio|omni)`)
	notChat    = regexp.MustCompile(`(embed|tts|whisper|transcribe|speech|guard|moderation|rerank|image-generation|dall-e)`)
)

// guessCaps guesses from the model name what a chat model takes.
func guessCaps(model, category string) []string {
	m := strings.ToLower(model)
	if (category != "" && category != types.CategoryText) || notChat.MatchString(m) {
		return nil
	}
	var out []string
	if audioName.MatchString(m) {
		out = append(out, types.CapAudio)
	}
	if visionName.MatchString(m) || (strings.Contains(m, "gemma-3") && !strings.Contains(m, "gemma-3-1b") && !strings.Contains(m, "gemma-3:1b")) {
		out = append(out, types.CapVision)
	}
	return out
}

// DefaultCaps is what airouter assumes about a model nobody has set up: the built-in
// list (Gemini) or a guess from the model name. source is "preset", "guessed" or "".
func DefaultCaps(baseURL, model, category string) (caps []string, source string) {
	p := types.ProviderConfig{BaseURL: baseURL, Model: model, Category: category}
	if c := presetCaps(p); c != nil {
		return c, types.CapsPreset
	}
	if c := guessCaps(model, category); c != nil {
		return c, types.CapsGuessed
	}
	return nil, ""
}

// effectiveCaps returns what a model can take, and where that came from.
func effectiveCaps(p types.ProviderConfig) ([]string, string) {
	if p.CapsSource != "" {
		return p.Caps, p.CapsSource
	}
	return DefaultCaps(p.BaseURL, p.Model, p.Category)
}

// ---- learned refusals ------------------------------------------------------------

const learnTTL = 6 * time.Hour

type capState struct {
	mu      sync.Mutex
	no      map[int64]map[string]time.Time // provider -> capability -> until
	tried   map[int64]time.Time            // provider -> last discovery attempt
	disable bool                           // tests
}

func (r *Router) learnUnsupported(id int64, caps []string, now time.Time) {
	r.caps.mu.Lock()
	defer r.caps.mu.Unlock()
	if r.caps.no == nil {
		r.caps.no = map[int64]map[string]time.Time{}
	}
	if r.caps.no[id] == nil {
		r.caps.no[id] = map[string]time.Time{}
	}
	for _, c := range caps {
		r.caps.no[id][c] = now.Add(learnTTL)
	}
}

func (r *Router) learnedNo(id int64, capName string, now time.Time) bool {
	r.caps.mu.Lock()
	defer r.caps.mu.Unlock()
	until, ok := r.caps.no[id][capName]
	return ok && now.Before(until)
}

// capSet is the effective capability set of a model right now: declared, minus
// anything it recently refused.
func (r *Router) capSet(p types.ProviderConfig, now time.Time) map[string]bool {
	out := map[string]bool{}
	caps, _ := effectiveCaps(p)
	for _, c := range caps {
		if !r.learnedNo(p.ID, c, now) {
			out[c] = true
		}
	}
	return out
}

// attachmentRefusal recognises an upstream error that means "this model cannot
// take that kind of input", as opposed to any other 400 (a bad temperature, a
// corrupt image, a too long prompt). It needs BOTH a word about the kind of
// input and a word about not supporting it, or an explicit multimodal message.
func attachmentRefusal(err error) bool {
	var he *types.HTTPError
	if !errors.As(err, &he) || (he.Code != 400 && he.Code != 415 && he.Code != 422) {
		return false
	}
	b := strings.ToLower(he.Body)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(b, w) {
				return true
			}
		}
		return false
	}
	if has("multimodal", "modalit", "vision", "text-only", "text only", "image input", "image_url", "input_audio", "audio input", "file input") {
		return has("not", "unsupported", "only", "cannot", "can't", "invalid", "must")
	}
	return has("image", "audio", "pdf", "file") && has("not support", "unsupported", "doesn't support", "does not support", "not allowed", "cannot process")
}

// ---- the plan: what happens to each attachment on one model ----------------------

type itemPlan struct {
	it       *attachItem
	handling string // types.HandledNative | HandledText
}

func capFor(kind string) string {
	switch kind {
	case types.AttachImage:
		return types.CapVision
	case types.AttachAudio:
		return types.CapAudio
	case types.AttachPDF:
		return types.CapPDF
	}
	return ""
}

var ffmpegAvailable = func() bool { _, err := ffmpegPath(); return err == nil }

func nativeAudioFormat(mime string) bool { return mime == "audio/wav" || mime == "audio/mpeg" }

// planFor decides, for one model, how each attachment would be handled. ok is
// false (with a reason) when the model cannot take the request.
func (r *Router) planFor(p types.ProviderConfig, set *attachSet, mode string, now time.Time) (plans []itemPlan, textPDFs int, reason string, ok bool) {
	caps := r.capSet(p, now)
	ollama := p.Kind == "ollama"
	for _, it := range set.items {
		switch it.Kind {
		case types.AttachText:
			plans = append(plans, itemPlan{it, types.HandledText})
		case types.AttachImage:
			if !caps[types.CapVision] {
				return nil, 0, "no vision capability", false
			}
			plans = append(plans, itemPlan{it, types.HandledNative})
		case types.AttachAudio:
			if ollama || !caps[types.CapAudio] {
				return nil, 0, "no audio capability", false
			}
			if !nativeAudioFormat(it.Mime) && !ffmpegAvailable() {
				return nil, 0, "audio must be wav or mp3 (ffmpeg is needed to convert " + it.Mime + ")", false
			}
			plans = append(plans, itemPlan{it, types.HandledNative})
		case types.AttachPDF:
			native := !ollama && caps[types.CapPDF]
			switch {
			case mode == types.AttachModeNative:
				if !native {
					return nil, 0, "no pdf capability (attach mode native)", false
				}
				plans = append(plans, itemPlan{it, types.HandledNative})
			case mode == types.AttachModeText:
				if !pdfTextAvailable() {
					return nil, 0, errNoPDFText.Error(), false
				}
				plans = append(plans, itemPlan{it, types.HandledText})
				textPDFs++
			case native:
				plans = append(plans, itemPlan{it, types.HandledNative})
			case pdfTextAvailable():
				plans = append(plans, itemPlan{it, types.HandledText})
				textPDFs++
			default:
				return nil, 0, "no pdf capability and " + errNoPDFText.Error(), false
			}
		}
	}
	return plans, textPDFs, "", true
}

// filterByAttachments keeps the models that can take the request and puts the
// ones that take every file natively before the ones that must read PDFs as text.
func (r *Router) filterByAttachments(ctx context.Context, cands []candidate, set *attachSet, mode string, now time.Time) ([]candidate, error) {
	type scored struct {
		c    candidate
		text int
	}
	var keep []scored
	reasons := map[string]string{}
	for i := range cands {
		r.autoDiscover(ctx, &cands[i])
		if _, text, why, ok := r.planFor(cands[i].cfg, set, mode, now); ok {
			keep = append(keep, scored{cands[i], text})
		} else {
			reasons[cands[i].cfg.Name] = why
		}
	}
	if len(keep) == 0 {
		needs := map[string]bool{}
		for _, it := range set.items {
			switch it.Kind {
			case types.AttachImage, types.AttachAudio:
				needs[capFor(it.Kind)] = true
			case types.AttachPDF:
				if mode == types.AttachModeNative || !pdfTextAvailable() {
					needs[types.CapPDF] = true
				}
			}
		}
		var n []string
		for k := range needs {
			n = append(n, k)
		}
		sort.Strings(n)
		if len(n) == 0 {
			n = []string{"attachments"}
		}
		return nil, &types.NoCapableProviderError{Needs: n, Reasons: reasons}
	}
	sort.SliceStable(keep, func(i, j int) bool { return keep[i].text < keep[j].text })
	out := make([]candidate, len(keep))
	for i := range keep {
		out[i] = keep[i].c
	}
	return out, nil
}

// ---- discovery -------------------------------------------------------------------

const discoverRetry = 10 * time.Minute

// discoverCaps asks the provider's own API what the model can take. ok is false
// when the provider cannot tell (unknown model, old server, no such API).
func (r *Router) discoverCaps(ctx context.Context, p types.ProviderConfig) (caps []string, ok bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	switch {
	case p.Kind == "ollama":
		raw, _ := json.Marshal(map[string]string{"model": p.Model})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/api/show", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		body, err := r.doDiscovery(req)
		if err != nil {
			return nil, false, err
		}
		var out struct {
			Capabilities []string `json:"capabilities"`
		}
		if json.Unmarshal(body, &out) != nil || out.Capabilities == nil {
			return nil, false, nil // an older Ollama does not report capabilities
		}
		for _, c := range out.Capabilities {
			if c == "vision" {
				caps = append(caps, types.CapVision)
			}
		}
		return caps, true, nil
	case strings.Contains(p.BaseURL, "openrouter.ai"):
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.BaseURL, "/")+"/models", nil)
		if k := p.ResolveKey(); k != "" {
			req.Header.Set("Authorization", "Bearer "+k)
		}
		body, err := r.doDiscovery(req)
		if err != nil {
			return nil, false, err
		}
		var out struct {
			Data []struct {
				ID           string `json:"id"`
				Architecture struct {
					Input []string `json:"input_modalities"`
				} `json:"architecture"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, false, err
		}
		for _, m := range out.Data {
			if m.ID != p.Model {
				continue
			}
			for _, in := range m.Architecture.Input {
				switch in {
				case "image":
					caps = append(caps, types.CapVision)
				case "audio":
					caps = append(caps, types.CapAudio)
				case "file":
					caps = append(caps, types.CapPDF)
				}
			}
			sort.Strings(caps)
			return caps, true, nil
		}
		return nil, false, nil // model id not in the list
	}
	return nil, false, nil
}

func (r *Router) doDiscovery(req *http.Request) ([]byte, error) {
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return body, nil
}

// autoDiscover fills in a model's capabilities the first time they are needed,
// for providers that can report them (Ollama, OpenRouter) and that nobody set by
// hand. The result is saved, so it happens once; failures are retried later.
func (r *Router) autoDiscover(ctx context.Context, c *candidate) {
	p := c.cfg
	if p.CapsSource != "" || r.caps.disable || p.ID == 0 || presetCaps(p) != nil {
		return
	}
	if p.Kind != "ollama" && !strings.Contains(p.BaseURL, "openrouter.ai") {
		return
	}
	now := r.now()
	r.caps.mu.Lock()
	if r.caps.tried == nil {
		r.caps.tried = map[int64]time.Time{}
	}
	if last, ok := r.caps.tried[p.ID]; ok && now.Sub(last) < discoverRetry {
		r.caps.mu.Unlock()
		return
	}
	r.caps.tried[p.ID] = now
	r.caps.mu.Unlock()
	caps, ok, err := r.discoverCaps(ctx, p)
	if err != nil || !ok {
		return
	}
	if err := r.store.SetProviderCaps(ctx, p.ID, caps, types.CapsDiscovered); err == nil {
		c.cfg.Caps, c.cfg.CapsSource = caps, types.CapsDiscovered
		_ = r.Refresh(ctx) // later requests must see it now, not after the next periodic refresh
	}
}

// ---- public API ------------------------------------------------------------------

func (r *Router) providerByID(ctx context.Context, id int64) (*types.ProviderConfig, error) {
	ps, err := r.store.ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	for i := range ps {
		if ps[i].ID == id {
			return &ps[i], nil
		}
	}
	return nil, types.ErrNotFound
}

// SetProviderCaps sets a model's capabilities by hand ("manual": never overwritten
// by discovery). Pass an empty list to say "text only".
func (r *Router) SetProviderCaps(ctx context.Context, id int64, caps []string) error {
	norm, err := types.NormalizeCaps(caps)
	if err != nil {
		return fmt.Errorf("%w: %v", types.ErrBadRequest, err)
	}
	if err := r.store.SetProviderCaps(ctx, id, norm, types.CapsManual); err != nil {
		return err
	}
	_ = r.Refresh(ctx)
	return nil
}

// ResetProviderCaps goes back to automatic capabilities (built-in guess or discovery).
func (r *Router) ResetProviderCaps(ctx context.Context, id int64) error {
	if err := r.store.SetProviderCaps(ctx, id, nil, ""); err != nil {
		return err
	}
	r.caps.mu.Lock()
	delete(r.caps.tried, id)
	delete(r.caps.no, id)
	r.caps.mu.Unlock()
	_ = r.Refresh(ctx)
	return nil
}

// DiscoverCaps asks the provider what the model can take and saves it. A manual
// setting is kept unless force is true. It returns what is now in effect.
func (r *Router) DiscoverCaps(ctx context.Context, id int64, force bool) ([]string, string, error) {
	p, err := r.providerByID(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if p.CapsSource == types.CapsManual && !force {
		return p.Caps, p.CapsSource, nil
	}
	caps, ok, err := r.discoverCaps(ctx, *p)
	if err != nil {
		return nil, "", fmt.Errorf("discovery failed: %w", err)
	}
	if !ok {
		if c, src := DefaultCaps(p.BaseURL, p.Model, p.Category); c != nil {
			return c, src, nil // not saved: it is only what airouter assumes
		}
		return nil, "", fmt.Errorf("%w: this provider cannot report model capabilities (only Ollama and OpenRouter can) and the model name gives no hint; set them with: provider caps %d vision,pdf", types.ErrBadRequest, id)
	}
	if err := r.store.SetProviderCaps(ctx, id, caps, types.CapsDiscovered); err != nil {
		return nil, "", err
	}
	_ = r.Refresh(ctx)
	return caps, types.CapsDiscovered, nil
}

// SetTenantProviderCaps sets the capabilities of one of the tenant's OWN models.
func (r *Router) SetTenantProviderCaps(ctx context.Context, tenantID string, id int64, caps []string) error {
	if _, err := r.ownedProvider(ctx, tenantID, id); err != nil {
		return err
	}
	return r.SetProviderCaps(ctx, id, caps)
}

// ResetTenantProviderCaps goes back to automatic capabilities for one of the tenant's own models.
func (r *Router) ResetTenantProviderCaps(ctx context.Context, tenantID string, id int64) error {
	if _, err := r.ownedProvider(ctx, tenantID, id); err != nil {
		return err
	}
	return r.ResetProviderCaps(ctx, id)
}

// DiscoverTenantCaps runs capability discovery for one of the tenant's own models.
func (r *Router) DiscoverTenantCaps(ctx context.Context, tenantID string, id int64, force bool) ([]string, string, error) {
	if _, err := r.ownedProvider(ctx, tenantID, id); err != nil {
		return nil, "", err
	}
	return r.DiscoverCaps(ctx, id, force)
}
