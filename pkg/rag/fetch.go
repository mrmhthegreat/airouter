package rag

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// FetchOptions controls adding a web page by address. The server fetches pages on
// behalf of callers, so by default it refuses addresses inside your own network.
type FetchOptions struct {
	Disabled     bool // refuse every address
	AllowPrivate bool // also allow loopback, private and link-local addresses (an intranet wiki, a local server)
	Timeout      time.Duration
}

const (
	fetchTimeout   = 25 * time.Second
	maxRedirects   = 5
	fetchUserAgent = "airouter-knowledge/1.0 (+https://github.com/mrmhthegreat/airouter)"
)

var errBlockedAddr = errors.New("that address is inside a private network and is blocked (the operator can allow it)")

// blockedIP reports whether an address must not be fetched: loopback, private
// ranges, link-local (including the 169.254.169.254 cloud metadata service),
// carrier-grade NAT, multicast and unspecified addresses, and IPv6 forms that
// wrap an IPv4 address (NAT64, 6to4, Teredo, IPv4-compatible).
func blockedIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() {
		return true
	}
	if ip.Is4() {
		b := ip.As4()
		if b[0] == 100 && b[1]&0xC0 == 64 { // 100.64.0.0/10
			return true
		}
		if b[0] == 0 || b[0] >= 240 { // "this network" and reserved
			return true
		}
		if b[0] == 192 && b[1] == 0 && b[2] == 0 { // 192.0.0.0/24, reserved for protocol use
			return true
		}
		if b[0] == 198 && b[1]&0xFE == 18 { // 198.18.0.0/15, benchmarking (also used for internal routing)
			return true
		}
		return false
	}
	// IPv6 addresses that carry an IPv4 address inside them must be judged by that
	// IPv4 address, or a name could point at 169.254.169.254 through a translation prefix.
	b := ip.As16()
	zero := func(x []byte) bool {
		for _, c := range x {
			if c != 0 {
				return false
			}
		}
		return true
	}
	switch {
	case zero(b[:12]): // ::/96, IPv4-compatible (deprecated; also ::1 and ::)
		return true
	case b[0] == 0x00 && b[1] == 0x64 && b[2] == 0xff && b[3] == 0x9b && zero(b[4:12]): // 64:ff9b::/96, NAT64
		return blockedIP(netip.AddrFrom4([4]byte(b[12:16])))
	case b[0] == 0x00 && b[1] == 0x64 && b[2] == 0xff && b[3] == 0x9b && b[4] == 0x00 && b[5] == 0x01: // 64:ff9b:1::/48, local NAT64
		return true
	case b[0] == 0x20 && b[1] == 0x02: // 2002::/16, 6to4
		return blockedIP(netip.AddrFrom4([4]byte(b[2:6])))
	case b[0] == 0x20 && b[1] == 0x01 && b[2] == 0 && b[3] == 0: // 2001::/32, Teredo
		return true
	}
	return false
}

func (o FetchOptions) client() *http.Client {
	d := &net.Dialer{
		Timeout: 10 * time.Second,
		// Control runs after the name was resolved, on the address that is really
		// being connected to, so a name that points inside the network (or changes
		// its answer between lookups) cannot get past the check.
		Control: func(_, address string, _ syscall.RawConn) error {
			if o.AllowPrivate {
				return nil
			}
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip, err := netip.ParseAddr(host)
			if err != nil || blockedIP(ip) {
				return errBlockedAddr
			}
			return nil
		},
	}
	tr := &http.Transport{
		Proxy:                 nil, // never through a proxy taken from the environment: that would skip the check
		DialContext:           d.DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		MaxIdleConns:          2,
		DisableKeepAlives:     true,
	}
	to := o.Timeout
	if to <= 0 {
		to = fetchTimeout
	}
	return &http.Client{
		Transport: tr,
		Timeout:   to,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("redirected to an address that is not http or https")
			}
			return nil
		},
	}
}

var pageTitleRE = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

// Fetched is a downloaded page or file.
type Fetched struct {
	Name   string // a file name that tells Extract what the content is
	Data   []byte
	Source string // the final address, after redirects
}

// fetchURL downloads one page. Only http and https are allowed; the answer must be
// a page or document type and no larger than MaxFileBytes.
func (o FetchOptions) fetchURL(ctx context.Context, raw string) (*Fetched, error) {
	if o.Disabled {
		return nil, fmt.Errorf("%w: adding pages by address is off", ErrDisabled)
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("%w: url must be a full http:// or https:// address", ErrBadInput)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: addresses with a user name or password are not allowed", ErrBadInput)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadInput, err)
	}
	req.Header.Set("User-Agent", fetchUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain,text/markdown,application/pdf;q=0.9,*/*;q=0.1")
	resp, err := o.client().Do(req)
	if err != nil {
		if errors.Is(err, errBlockedAddr) || strings.Contains(err.Error(), errBlockedAddr.Error()) {
			return nil, fmt.Errorf("%w: %v", ErrBadInput, errBlockedAddr)
		}
		return nil, fmt.Errorf("%w: could not fetch %s: %v", ErrBadInput, u.Host, cleanFetchErr(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%w: %s answered with status %d", ErrBadInput, u.Host, resp.StatusCode)
	}
	if resp.ContentLength > MaxFileBytes {
		return nil, fmt.Errorf("%w: the page is larger than %d MB", ErrLimit, MaxFileBytes>>20)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: could not read the page: %v", ErrBadInput, cleanFetchErr(err))
	}
	if len(data) > MaxFileBytes {
		return nil, fmt.Errorf("%w: the page is larger than %d MB", ErrLimit, MaxFileBytes>>20)
	}
	final := resp.Request.URL
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	ext := ""
	switch ct {
	case "text/html", "application/xhtml+xml", "":
		ext = ".html"
	case "text/plain":
		ext = ".txt"
	case "text/markdown", "text/x-markdown":
		ext = ".md"
	case "application/pdf":
		ext = ".pdf"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		ext = ".docx"
	default:
		return nil, fmt.Errorf("%w: %s is %s, which cannot be read (pages, text, Markdown, PDF and Word files can)", ErrUnsupported, final.Host, ct)
	}
	if ct == "" && !looksHTML(data) { // no type given: sniff
		if strings.HasPrefix(string(data[:min(len(data), 5)]), "%PDF-") {
			ext = ".pdf"
		} else {
			ext = ".txt"
		}
	}
	name := ""
	if ext == ".html" {
		if m := pageTitleRE.FindSubmatch(data[:min(len(data), 64<<10)]); m != nil {
			name = strings.Join(strings.Fields(html.UnescapeString(string(m[1]))), " ")
		}
	}
	if name == "" {
		base := path.Base(final.Path)
		if base == "." || base == "/" || base == "" {
			base = final.Host
		}
		name = strings.TrimSuffix(base, path.Ext(base))
	}
	name = strings.NewReplacer("/", "-", "\\", "-", "\x00", "").Replace(name)
	if r := []rune(name); len(r) > 90 {
		name = string(r[:90])
	}
	return &Fetched{Name: name + ext, Data: data, Source: final.String()}, nil
}

func looksHTML(b []byte) bool {
	h := strings.ToLower(string(b[:min(len(b), 1024)]))
	return strings.Contains(h, "<html") || strings.Contains(h, "<!doctype html") || strings.Contains(h, "<body") || strings.Contains(h, "<p>")
}

func cleanFetchErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err.Error()
}

func parseAddr(s string) (netip.Addr, error) { return netip.ParseAddr(s) }
