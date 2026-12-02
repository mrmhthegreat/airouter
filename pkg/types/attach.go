package types

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// ---- Attachments ---------------------------------------------------------------

// Attachment kinds, as detected from the file itself (not only its name).
const (
	AttachImage = "image" // png, jpeg, gif, webp (needs a "vision" model)
	AttachPDF   = "pdf"   // application/pdf (native on a "pdf" model, otherwise read as text)
	AttachAudio = "audio" // wav, mp3, ... (needs an "audio" model)
	AttachText  = "text"  // txt, md, csv, json, code, html, docx ...: always read as text, any model can take it
)

// Attachment is one file sent with a message. Data is the raw bytes (in JSON it
// is a base64 string). URLs are not fetched: the server never makes requests on
// a caller's behalf.
type Attachment struct {
	Filename string `json:"filename,omitempty"`
	MimeType string `json:"mime_type,omitempty"` // optional: detected from the bytes when empty
	Data     []byte `json:"data,omitempty"`
}

// Attachment handling, reported per file in Response.Attachments.
const (
	HandledNative  = "native"  // the model received the file itself (image, PDF or audio)
	HandledText    = "text"    // the file was converted to text and put in the prompt
	HandledSkipped = "skipped" // not used (see Note)
)

// AttachmentResult tells the caller what happened to one attachment, so an app
// can say "your PDF was read as text" or "the image was not seen".
type AttachmentResult struct {
	Filename string `json:"filename,omitempty"`
	Kind     string `json:"kind"`
	MimeType string `json:"mime_type,omitempty"`
	Size     int    `json:"size"`
	SHA256   string `json:"sha256,omitempty"`
	Handling string `json:"handling"`
	Chars    int    `json:"chars,omitempty"` // text handling: characters put in the prompt
	Note     string `json:"note,omitempty"`  // e.g. "truncated to 200000 characters", "scanned PDF: no text found"
}

// Attachment modes for Request.AttachMode.
const (
	AttachModeAuto   = ""       // the model gets the native file when it can, otherwise text (default)
	AttachModeNative = "native" // only models that take the file natively; never convert
	AttachModeText   = "text"   // convert PDFs and documents to text even when the model could take them (images and audio stay native)
)

// ---- Model capabilities --------------------------------------------------------

// Model capabilities, set per model (provider config).
const (
	CapVision = "vision" // accepts images
	CapPDF    = "pdf"    // accepts PDF files natively (otherwise PDFs are read as text)
	CapAudio  = "audio"  // accepts audio input (wav, mp3)
)

// Where a model's capabilities came from.
const (
	CapsManual     = "manual"     // set by a person: never overwritten
	CapsDiscovered = "discovered" // reported by the provider's own API (Ollama, OpenRouter)
	CapsPreset     = "preset"     // a built-in default for known models (e.g. Gemini)
	CapsGuessed    = "guessed"    // a guess from the model name (e.g. "-vl", "gpt-4o"): corrected when the model refuses a file
)

// NormalizeCaps lower-cases, de-duplicates, sorts and validates capabilities.
// "image" and "images" are accepted for "vision"; "text" and "" are ignored
// (every model reads text).
func NormalizeCaps(in []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, c := range in {
		for _, part := range strings.Split(c, ",") {
			c := strings.ToLower(strings.TrimSpace(part))
			switch c {
			case "", "text":
				continue
			case "image", "images":
				c = CapVision
			case "pdfs", "document", "documents":
				c = CapPDF
			case CapVision, CapPDF, CapAudio:
			default:
				return nil, fmt.Errorf("unknown capability %q (use vision, pdf, audio)", c)
			}
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// HasCap reports whether the model declares capability c.
func (p ProviderConfig) HasCap(c string) bool {
	for _, x := range p.Caps {
		if x == c {
			return true
		}
	}
	return false
}

// NoCapableProviderError means attachments were sent but no model that can take them is available.
type NoCapableProviderError struct {
	Needs   []string          // what the request needs, e.g. ["vision"]
	Reasons map[string]string // provider name -> why it cannot take the request
}

func (e *NoCapableProviderError) Error() string {
	return fmt.Sprintf("airouter: no model can take this request: it needs %s. Mark a model with that capability (airouter provider caps ID %s) or let airouter discover it (airouter provider discover)",
		strings.Join(e.Needs, ", "), strings.Join(e.Needs, ","))
}

// ---- History -------------------------------------------------------------------

// History entry kinds.
const (
	HistoryChat       = "chat"
	HistorySpeak      = "speak"
	HistoryTranscribe = "transcribe"
	HistoryEmbed      = "embed"
)

// HistoryEntry is one saved request and its result.
type HistoryEntry struct {
	ID             string             `json:"id"`
	TenantID       string             `json:"tenant_id"`
	CreatedAt      time.Time          `json:"created_at"`
	Kind           string             `json:"kind"`
	ConversationID string             `json:"conversation_id,omitempty"`
	Provider       string             `json:"provider,omitempty"`
	Model          string             `json:"model,omitempty"`
	Own            bool               `json:"own"`
	Status         string             `json:"status"` // ok | error
	Error          string             `json:"error,omitempty"`
	System         string             `json:"system,omitempty"`
	Prompt         string             `json:"prompt,omitempty"`   // the last user message
	Messages       []Message          `json:"messages,omitempty"` // everything the caller sent (chat), attachments as metadata only
	Attachments    []AttachmentResult `json:"attachments,omitempty"`
	Response       string             `json:"response,omitempty"`
	Tokens         int                `json:"tokens,omitempty"`
	LatencyMS      int64              `json:"latency_ms,omitempty"`
	Attempts       []Attempt          `json:"attempts,omitempty"`
	Metadata       map[string]string  `json:"metadata,omitempty"`
	Truncated      bool               `json:"truncated,omitempty"` // prompt or response was cut to the size limit
}

// HistoryQuery filters ListHistory. Results are newest first.
type HistoryQuery struct {
	TenantID       string
	Kind           string
	Provider       string
	Model          string
	ConversationID string
	Status         string
	Since, Until   time.Time
	Search         string // case-insensitive text in prompt, system or response
	Limit          int    // default 50, max 200
	Cursor         string // from the previous page's next cursor
}

// HistoryDelete says what DeleteHistory removes. At least one field must be set.
type HistoryDelete struct {
	IDs            []string
	ConversationID string
	Before         time.Time
	All            bool
}

// ConversationSummary is one row of the conversation list.
type ConversationSummary struct {
	ConversationID string    `json:"conversation_id"`
	Entries        int       `json:"entries"`
	FirstAt        time.Time `json:"first_at"`
	LastAt         time.Time `json:"last_at"`
	LastProvider   string    `json:"last_provider,omitempty"`
	LastModel      string    `json:"last_model,omitempty"`
	Title          string    `json:"title,omitempty"` // the first prompt of the conversation, cut short
}
