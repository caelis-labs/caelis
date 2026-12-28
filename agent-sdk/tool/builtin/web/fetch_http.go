package web

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

const sniffPrefixBytes = 8 * 1024

type fetchContentKind int

const (
	contentKindText fetchContentKind = iota
	contentKindHTML
	contentKindPDF
	contentKindBinary
)

type fetchResponseMeta struct {
	requestURL   string
	finalURL     string
	contentType  string
	mimeType     string
	detectedType string
	kind         fetchContentKind
	statusCode   int
}

func fetchHTTPClient(cfg FetchConfig) *http.Client {
	client := cfg.Client
	if client == nil {
		client = &http.Client{}
	}
	if cfg.AllowPrivateNetwork {
		return client
	}
	copied := *client
	copied.Transport = fetchHTTPTransport(client.Transport)
	existing := copied.CheckRedirect
	copied.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req != nil && req.URL != nil {
			if err := rejectPrivateFetchTarget(req.Context(), req.URL); err != nil {
				return err
			}
		}
		if existing != nil {
			return existing(req, via)
		}
		return defaultFetchCheckRedirect(req, via)
	}
	return &copied
}

func defaultFetchCheckRedirect(_ *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	return nil
}

func fetchHTTPTransport(base http.RoundTripper) http.RoundTripper {
	var tr *http.Transport
	switch typed := base.(type) {
	case nil:
		if defaultTransport, ok := http.DefaultTransport.(*http.Transport); ok {
			tr = defaultTransport.Clone()
		}
	case *http.Transport:
		tr = typed.Clone()
	}
	if tr == nil {
		tr = &http.Transport{}
	}
	dialer := &net.Dialer{Timeout: defaultFetchTimeout, KeepAlive: defaultFetchTimeout}
	tr.Proxy = nil
	clearLegacyTransportDialers(tr)
	tr.DialTLSContext = nil
	tr.DialContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve host %q: %w", host, err)
		}
		for _, addr := range ips {
			if isBlockedFetchIP(addr.IP) {
				return nil, fmt.Errorf("refusing to fetch private or local network address %s", addr.IP.String())
			}
		}
		var lastErr error
		for _, addr := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(addr.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("host %q resolved to no addresses", host)
	}
	return tr
}

func clearLegacyTransportDialers(tr *http.Transport) {
	if tr == nil {
		return
	}
	value := reflect.ValueOf(tr).Elem()
	for _, name := range []string{"Dial", "DialTLS"} {
		field := value.FieldByName(name)
		if field.IsValid() && field.CanSet() {
			field.SetZero()
		}
	}
}

func (t *FetchTool) fetch(ctx context.Context, u *url.URL, format string) (fetchResponseMeta, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fetchResponseMeta{}, "", err
	}
	req.Header.Set("User-Agent", "caelis-web-fetch")
	req.Header.Set("Accept", acceptHeader(format))
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	resp, err := t.client.Do(req)
	if err != nil {
		return fetchResponseMeta{}, "", err
	}
	defer resp.Body.Close()

	finalURL := resolveFinalURL(u, resp)
	contentType := resp.Header.Get("Content-Type")
	mediaType, params, _ := mime.ParseMediaType(contentType)
	declaredMime := strings.ToLower(strings.TrimSpace(mediaType))
	declaredCharset := strings.ToLower(strings.TrimSpace(params["charset"]))

	meta := fetchResponseMeta{
		requestURL:  u.String(),
		finalURL:    finalURL,
		contentType: contentType,
		mimeType:    declaredMime,
		statusCode:  resp.StatusCode,
	}

	if resp.StatusCode >= 400 {
		return fetchResponseMeta{}, "", fmt.Errorf("HTTP status %d", resp.StatusCode)
	}

	// Reject known unsupported non-PDF binaries immediately before downloading the body.
	if isKnownUnsupportedBinaryMime(declaredMime) {
		meta.kind = contentKindBinary
		meta.detectedType = declaredMime
		return meta, "", nil
	}

	// Read a bounded prefix first so classification happens before charset decoding
	// and before downloading large unsupported bodies.
	prefixCap := min(int64(sniffPrefixBytes), t.cfg.MaxResponseBytes+1)
	prefix, err := readBounded(ctx, resp.Body, prefixCap)
	if err != nil {
		return fetchResponseMeta{}, "", err
	}

	kind, detectedType := classifyBeforeDecode(declaredMime, declaredCharset, prefix)
	meta.kind = kind
	meta.detectedType = detectedType
	if kind == contentKindPDF || kind == contentKindBinary {
		return meta, "", nil
	}

	// Enforce declared and streamed response size limits for supported content.
	if resp.ContentLength > t.cfg.MaxResponseBytes {
		return fetchResponseMeta{}, "", tool.NewError(errorcode.ResourceExhausted, fmt.Sprintf("response too large (%d bytes, limit %d)", resp.ContentLength, t.cfg.MaxResponseBytes))
	}
	if int64(len(prefix)) > t.cfg.MaxResponseBytes {
		return fetchResponseMeta{}, "", tool.NewError(errorcode.ResourceExhausted, fmt.Sprintf("response too large (limit %d bytes)", t.cfg.MaxResponseBytes))
	}

	remainingLimit := t.cfg.MaxResponseBytes - int64(len(prefix)) + 1
	rest, err := readBounded(ctx, resp.Body, remainingLimit)
	if err != nil {
		return fetchResponseMeta{}, "", err
	}
	if int64(len(prefix))+int64(len(rest)) > t.cfg.MaxResponseBytes {
		return fetchResponseMeta{}, "", tool.NewError(errorcode.ResourceExhausted, fmt.Sprintf("response too large (limit %d bytes)", t.cfg.MaxResponseBytes))
	}

	raw := prefix
	if len(rest) > 0 {
		raw = make([]byte, len(prefix)+len(rest))
		copy(raw, prefix)
		copy(raw[len(prefix):], rest)
		// Guard against binary payloads hidden after a short textual header.
		if !isUTF16Or32(declaredCharset, raw) && bytes.IndexByte(rest, 0) >= 0 {
			meta.kind = contentKindBinary
			meta.detectedType = "application/octet-stream"
			return meta, "", nil
		}
	}

	decodeType := contentType
	if declaredMime == "" || declaredMime == "application/octet-stream" || declaredMime == "binary/octet-stream" {
		if kind == contentKindHTML {
			decodeType = "text/html"
		} else {
			decodeType = "text/plain"
		}
		if declaredCharset != "" {
			decodeType += "; charset=" + declaredCharset
		}
	}

	decoded, err := decodeBody(raw, decodeType, declaredCharset, kind == contentKindHTML)
	if err != nil {
		return fetchResponseMeta{}, "", err
	}
	text := string(decoded)
	if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "\uFFFD")
	}
	return meta, text, nil
}

func resolveFinalURL(requested *url.URL, resp *http.Response) string {
	if resp == nil || resp.Request == nil || resp.Request.URL == nil {
		return requested.String()
	}
	final := *resp.Request.URL
	if final.Fragment == "" && requested != nil && requested.Fragment != "" &&
		final.Scheme == requested.Scheme && final.Host == requested.Host &&
		final.Path == requested.Path && final.RawQuery == requested.RawQuery {
		final.Fragment = requested.Fragment
	}
	return final.String()
}

func readBounded(ctx context.Context, r io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		return nil, nil
	}
	var buf bytes.Buffer
	chunk := make([]byte, min(int64(32*1024), limit))
	var total int64
	for total < limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		want := limit - total
		if int64(len(chunk)) > want {
			chunk = chunk[:want]
		}
		n, err := r.Read(chunk)
		if n > 0 {
			_, _ = buf.Write(chunk[:n])
			total += int64(n)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

func classifyBeforeDecode(declaredMime, declaredCharset string, prefix []byte) (fetchContentKind, string) {
	if isPDFMagic(prefix) {
		return contentKindPDF, "application/pdf"
	}
	if magicType := sniffBinaryMagic(prefix); magicType != "" {
		return contentKindBinary, magicType
	}
	if looksLikeBinaryBytes(prefix, declaredCharset) {
		if isPDFMime(declaredMime) {
			return contentKindPDF, "application/pdf"
		}
		return contentKindBinary, firstNonEmptyString(declaredMime, "application/octet-stream")
	}

	if isPDFMime(declaredMime) {
		// Handle servers that mislabel an HTML error/interstitial page as application/pdf.
		if looksLikeHTMLPrefix(prefix) {
			return contentKindHTML, "text/html"
		}
		return contentKindPDF, "application/pdf"
	}
	if isHTMLMime(declaredMime) {
		return contentKindHTML, declaredMime
	}
	if isExplicitTextualMime(declaredMime) {
		return contentKindText, declaredMime
	}

	// Missing, octet-stream, or unknown MIME: classify from the sniffed prefix.
	if looksLikeHTMLPrefix(prefix) {
		return contentKindHTML, "text/html"
	}
	if declaredMime == "" || declaredMime == "application/octet-stream" || declaredMime == "binary/octet-stream" {
		if len(prefix) == 0 || looksLikeTextPrefix(prefix, declaredCharset) {
			return contentKindText, "text/plain"
		}
		return contentKindBinary, "application/octet-stream"
	}
	// Unknown non-standard application/* type: allow only if the prefix is cleanly textual.
	if len(prefix) > 0 && looksLikeTextPrefix(prefix, declaredCharset) {
		return contentKindText, declaredMime
	}
	return contentKindBinary, declaredMime
}

func isPDFMime(mimeType string) bool {
	return mimeType == "application/pdf" || mimeType == "application/x-pdf"
}

func isHTMLMime(mimeType string) bool {
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	return mimeType == "text/html" || mimeType == "application/xhtml+xml"
}

func isExplicitTextualMime(mimeType string) bool {
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	if mimeType == "" {
		return false
	}
	if strings.HasPrefix(mimeType, "text/") {
		return true
	}
	if strings.HasSuffix(mimeType, "+json") || strings.HasSuffix(mimeType, "+yaml") || strings.HasSuffix(mimeType, "+xml") {
		return true
	}
	switch mimeType {
	case "application/json",
		"application/xml",
		"application/yaml",
		"application/x-yaml",
		"application/javascript",
		"application/x-javascript",
		"application/ecmascript",
		"application/typescript",
		"application/toml",
		"application/graphql",
		"application/sql",
		"application/x-sh",
		"application/x-shellscript",
		"application/x-ndjson",
		"application/jsonl",
		"application/jsonlines",
		"application/csv",
		"application/x-www-form-urlencoded":
		return true
	default:
		return false
	}
}

func isKnownUnsupportedBinaryMime(mimeType string) bool {
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	if mimeType == "" || mimeType == "image/svg+xml" {
		return false
	}
	if strings.HasPrefix(mimeType, "image/") ||
		strings.HasPrefix(mimeType, "audio/") ||
		strings.HasPrefix(mimeType, "video/") ||
		strings.HasPrefix(mimeType, "font/") ||
		strings.HasPrefix(mimeType, "application/vnd.openxmlformats-officedocument.") ||
		strings.HasPrefix(mimeType, "application/vnd.oasis.opendocument.") {
		return true
	}
	switch mimeType {
	case "application/zip",
		"application/gzip",
		"application/x-gzip",
		"application/x-tar",
		"application/x-bzip2",
		"application/x-xz",
		"application/zstd",
		"application/x-7z-compressed",
		"application/vnd.rar",
		"application/x-rar-compressed",
		"application/wasm",
		"application/java-archive",
		"application/x-executable",
		"application/x-mach-binary",
		"application/x-elf",
		"application/x-dosexec",
		"application/vnd.microsoft.portable-executable",
		"application/x-msdownload",
		"application/msword",
		"application/vnd.ms-excel",
		"application/vnd.ms-powerpoint",
		"application/epub+zip",
		"application/x-sqlite3",
		"application/vnd.sqlite3",
		"application/protobuf",
		"application/x-protobuf",
		"application/grpc",
		"application/cbor",
		"application/msgpack",
		"application/x-msgpack":
		return true
	default:
		return false
	}
}

func isPDFMagic(prefix []byte) bool {
	if len(prefix) < 8 {
		return false
	}
	// PDF spec allows the %PDF-x.y header within the first 1024 bytes.
	window := prefix
	if len(window) > 1024 {
		window = window[:1024]
	}
	idx := bytes.Index(window, []byte("%PDF-"))
	if idx < 0 || idx+8 > len(window) {
		return false
	}
	// Reject prose/code files that mention "%PDF-" inside regular leading text:
	// require only optional BOM/whitespace before the header, or binary bytes nearby.
	before := bytes.TrimPrefix(window[:idx], []byte{0xEF, 0xBB, 0xBF})
	if len(bytes.TrimSpace(before)) > 0 {
		return false
	}
	ver := window[idx+5 : idx+8]
	return ver[0] >= '0' && ver[0] <= '9' && ver[1] == '.' && ver[2] >= '0' && ver[2] <= '9'
}

func sniffBinaryMagic(prefix []byte) string {
	switch {
	case bytes.HasPrefix(prefix, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "image/png"
	case bytes.HasPrefix(prefix, []byte{0xFF, 0xD8, 0xFF}):
		return "image/jpeg"
	case bytes.HasPrefix(prefix, []byte("GIF87a")) || bytes.HasPrefix(prefix, []byte("GIF89a")):
		return "image/gif"
	case len(prefix) >= 12 && bytes.HasPrefix(prefix, []byte("RIFF")) && bytes.Equal(prefix[8:12], []byte("WEBP")):
		return "image/webp"
	case bytes.HasPrefix(prefix, []byte{'P', 'K', 0x03, 0x04}) || bytes.HasPrefix(prefix, []byte{'P', 'K', 0x05, 0x06}) || bytes.HasPrefix(prefix, []byte{'P', 'K', 0x07, 0x08}):
		return "application/zip"
	case bytes.HasPrefix(prefix, []byte{0x1F, 0x8B, 0x08}):
		return "application/gzip"
	case bytes.HasPrefix(prefix, []byte{0x28, 0xB5, 0x2F, 0xFD}):
		return "application/zstd"
	case bytes.HasPrefix(prefix, []byte{0xFD, '7', 'z', 'X', 'Z', 0x00}):
		return "application/x-xz"
	case len(prefix) >= 10 && bytes.HasPrefix(prefix, []byte("BZh")) && prefix[3] >= '1' && prefix[3] <= '9' && bytes.Equal(prefix[4:10], []byte{0x31, 0x41, 0x59, 0x26, 0x53, 0x59}):
		return "application/x-bzip2"
	case bytes.HasPrefix(prefix, []byte{'7', 'z', 0xBC, 0xAF, 0x27, 0x1C}):
		return "application/x-7z-compressed"
	case bytes.HasPrefix(prefix, []byte{0x7F, 'E', 'L', 'F'}):
		return "application/x-elf"
	case bytes.HasPrefix(prefix, []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}):
		return "application/wasm"
	case bytes.HasPrefix(prefix, []byte("SQLite format 3\x00")):
		return "application/vnd.sqlite3"
	case bytes.HasPrefix(prefix, []byte{0xFE, 0xED, 0xFA, 0xCE}) ||
		bytes.HasPrefix(prefix, []byte{0xFE, 0xED, 0xFA, 0xCF}) ||
		bytes.HasPrefix(prefix, []byte{0xCE, 0xFA, 0xED, 0xFE}) ||
		bytes.HasPrefix(prefix, []byte{0xCF, 0xFA, 0xED, 0xFE}) ||
		bytes.HasPrefix(prefix, []byte{0xCA, 0xFE, 0xBA, 0xBE}):
		return "application/x-mach-binary"
	case bytes.HasPrefix(prefix, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		return "video/webm"
	case bytes.HasPrefix(prefix, []byte("OggS")):
		return "application/ogg"
	case bytes.HasPrefix(prefix, []byte("fLaC")):
		return "audio/flac"
	case len(prefix) >= 12 && bytes.Equal(prefix[4:8], []byte("ftyp")):
		return "video/mp4"
	case bytes.HasPrefix(prefix, []byte("ID3")) && len(prefix) >= 10 && prefix[3] < 0xFF && prefix[4] < 0xFF && (prefix[6]&0x80) == 0 && (prefix[7]&0x80) == 0 && (prefix[8]&0x80) == 0 && (prefix[9]&0x80) == 0:
		return "audio/mpeg"
	case bytes.HasPrefix(prefix, []byte("wOFF")) || bytes.HasPrefix(prefix, []byte("wOF2")):
		return "font/woff"
	default:
		return ""
	}
}

func isUTF16Or32(declaredCharset string, data []byte) bool {
	if strings.HasPrefix(declaredCharset, "utf-16") || strings.HasPrefix(declaredCharset, "utf-32") {
		return true
	}
	if len(data) >= 4 {
		if bytes.HasPrefix(data, []byte{0xFF, 0xFE, 0x00, 0x00}) || bytes.HasPrefix(data, []byte{0x00, 0x00, 0xFE, 0xFF}) {
			return true
		}
	}
	if len(data) >= 2 {
		if bytes.HasPrefix(data, []byte{0xFF, 0xFE}) || bytes.HasPrefix(data, []byte{0xFE, 0xFF}) {
			return true
		}
	}
	return false
}

func looksLikeBinaryBytes(prefix []byte, declaredCharset string) bool {
	if len(prefix) == 0 {
		return false
	}
	if isUTF16Or32(declaredCharset, prefix) {
		return false
	}
	controlCount := 0
	for _, b := range prefix {
		if b == 0x00 {
			return true
		}
		if (b < 0x20 && b != '\t' && b != '\n' && b != '\r' && b != '\f' && b != '\v') || b == 0x7F {
			controlCount++
		}
	}
	// Reject payloads dominated by non-whitespace ASCII control bytes.
	return controlCount >= 4 && controlCount*10 > len(prefix)
}

func looksLikeTextPrefix(prefix []byte, declaredCharset string) bool {
	if len(prefix) == 0 {
		return true
	}
	if isUTF16Or32(declaredCharset, prefix) {
		return true
	}
	if looksLikeBinaryBytes(prefix, declaredCharset) {
		return false
	}
	// Trim up to 3 trailing bytes in case the prefix cut a multi-byte UTF-8 sequence.
	trimmed := prefix
	for i := 0; i < 3 && len(trimmed) > 0 && !utf8.Valid(trimmed); i++ {
		if (trimmed[len(trimmed)-1] & 0xC0) == 0x80 {
			trimmed = trimmed[:len(trimmed)-1]
			continue
		}
		if (trimmed[len(trimmed)-1] & 0x80) != 0 {
			trimmed = trimmed[:len(trimmed)-1]
		}
		break
	}
	if utf8.Valid(trimmed) {
		return true
	}
	// Non-UTF-8 single-byte encodings (e.g. ISO-8859-1) are allowed when an explicit
	// charset was declared and no binary bytes appeared.
	return declaredCharset != ""
}

func looksLikeHTMLPrefix(prefix []byte) bool {
	trimmed := bytes.TrimPrefix(prefix, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimSpace(trimmed)
	if len(trimmed) == 0 {
		return false
	}
	sampleLen := min(len(trimmed), 512)
	lower := strings.ToLower(string(trimmed[:sampleLen]))
	for _, sig := range []string{"<!doctype html", "<html", "<head", "<body", "<main", "<article"} {
		if strings.HasPrefix(lower, sig) {
			return true
		}
	}
	// Check after an optional leading HTML comment.
	if strings.HasPrefix(lower, "<!--") {
		if end := strings.Index(lower, "-->"); end >= 0 {
			after := strings.TrimSpace(lower[end+3:])
			for _, sig := range []string{"<!doctype html", "<html", "<head", "<body"} {
				if strings.HasPrefix(after, sig) {
					return true
				}
			}
		}
	}
	detected := http.DetectContentType(prefix)
	return strings.HasPrefix(strings.ToLower(detected), "text/html")
}

func decodeBody(raw []byte, contentType string, declaredCharset string, isHTML bool) ([]byte, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	// Precedence matches WHATWG Encoding / x/net/html/charset:
	// 1. BOM (UTF-8 BOM always wins over HTTP header and HTML <meta>; UTF-16/32 BOM goes to charset.NewReader).
	if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		if utf8.Valid(raw) {
			return bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), nil
		}
		reader, err := charset.NewReader(bytes.NewReader(raw), contentType)
		if err != nil {
			return nil, err
		}
		decoded, err := io.ReadAll(reader)
		if err != nil {
			return nil, err
		}
		return bytes.TrimPrefix(decoded, []byte{0xEF, 0xBB, 0xBF}), nil
	}
	if isUTF16Or32("", raw) {
		reader, err := charset.NewReader(bytes.NewReader(raw), contentType)
		if err != nil {
			return nil, err
		}
		decoded, err := io.ReadAll(reader)
		if err != nil {
			return nil, err
		}
		return bytes.TrimPrefix(decoded, []byte{0xEF, 0xBB, 0xBF}), nil
	}

	// 2. Explicit, recognized HTTP Content-Type charset wins over HTML <meta> and sniffing.
	hasRecognizedHTTPCharset := false
	if declaredCharset != "" {
		if enc, _ := charset.Lookup(declaredCharset); enc != nil {
			hasRecognizedHTTPCharset = true
		}
	}

	// 3. Without BOM or recognized HTTP charset, keep valid UTF-8 intact unless an HTML
	// document explicitly declares a non-UTF-8 <meta charset> in the leading 1024 bytes.
	// Note: x/net/html/charset.DetermineEncoding returns certain=false for BOTH explicit
	// <meta> prescan hits and its default windows-1252 fallback, so we explicitly prescan
	// <meta> to distinguish declared windows-1252/iso-8859-1 from undeclared ASCII prefixes.
	if !hasRecognizedHTTPCharset && utf8.Valid(raw) {
		if !isHTML {
			return raw, nil
		}
		metaCharset := detectHTMLMetaCharset(raw)
		if metaCharset == "" || metaCharset == "utf-8" {
			return raw, nil
		}
	}

	reader, err := charset.NewReader(bytes.NewReader(raw), contentType)
	if err != nil {
		return nil, err
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	return bytes.TrimPrefix(decoded, []byte{0xEF, 0xBB, 0xBF}), nil
}

// detectHTMLMetaCharset scans the leading 1024 bytes of raw HTML for an explicit
// <meta charset="..."> or <meta http-equiv="content-type" content="...; charset=...">
// declaration matching x/net/html/charset's prescan rules. Returns the canonical
// WHATWG encoding name (with utf-16* normalized to utf-8 per WHATWG), or "" if none.
func detectHTMLMetaCharset(raw []byte) string {
	window := raw
	if len(window) > 1024 {
		window = window[:1024]
	}
	z := html.NewTokenizer(bytes.NewReader(window))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return ""
		case html.StartTagToken, html.SelfClosingTagToken:
			tagName, hasAttr := z.TagName()
			if !bytes.Equal(tagName, []byte("meta")) {
				continue
			}
			const (
				dontKnow = iota
				doNeedPragma
				doNotNeedPragma
			)
			needPragma := dontKnow
			gotPragma := false
			seenAttrs := make(map[string]bool)
			var name string
			var found bool
			for hasAttr {
				key, val, more := z.TagAttr()
				hasAttr = more
				ks := string(key)
				if seenAttrs[ks] {
					continue
				}
				seenAttrs[ks] = true
				valStr := strings.ToLower(string(val))
				switch ks {
				case "http-equiv":
					if valStr == "content-type" {
						gotPragma = true
					}
				case "content":
					if !found {
						if extracted := extractMetaContentCharset(valStr); extracted != "" {
							if enc, canonical := charset.Lookup(extracted); enc != nil {
								name = canonical
								found = true
								needPragma = doNeedPragma
							}
						}
					}
				case "charset":
					if enc, canonical := charset.Lookup(valStr); enc != nil {
						name = canonical
						found = true
						needPragma = doNotNeedPragma
					} else {
						name = ""
						found = false
						needPragma = doNotNeedPragma
					}
				}
			}
			if needPragma == dontKnow || (needPragma == doNeedPragma && !gotPragma) || !found {
				continue
			}
			if strings.HasPrefix(name, "utf-16") {
				return "utf-8"
			}
			return name
		}
	}
}

func extractMetaContentCharset(s string) string {
	for s != "" {
		idx := strings.Index(s, "charset")
		if idx < 0 {
			return ""
		}
		s = strings.TrimLeft(s[idx+len("charset"):], " \t\n\f\r")
		if !strings.HasPrefix(s, "=") {
			continue
		}
		s = strings.TrimLeft(s[1:], " \t\n\f\r")
		if s == "" {
			return ""
		}
		if q := s[0]; q == '"' || q == '\'' {
			s = s[1:]
			end := strings.IndexByte(s, q)
			if end < 0 {
				return ""
			}
			return s[:end]
		}
		end := strings.IndexAny(s, "; \t\n\f\r")
		if end < 0 {
			return s
		}
		return s[:end]
	}
	return ""
}

func validateFetchURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("URL must start with http:// or https://")
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return nil, fmt.Errorf("URL host is required")
	}
	return u, nil
}

func rejectPrivateFetchTarget(ctx context.Context, u *url.URL) error {
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("URL host is required")
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("resolve host %q: %w", host, err)
	}
	for _, addr := range ips {
		if isBlockedFetchIP(addr.IP) {
			return fmt.Errorf("refusing to fetch private or local network address %s", addr.IP.String())
		}
	}
	return nil
}

func isBlockedFetchIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	return ip.IsUnspecified() ||
		ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast()
}

func normalizeFetchFormat(format string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "markdown":
		return "markdown", nil
	case "text", "html":
		return strings.ToLower(strings.TrimSpace(format)), nil
	default:
		return "", fmt.Errorf("format must be one of markdown, text, or html")
	}
}

func acceptHeader(format string) string {
	switch format {
	case "markdown":
		return "text/markdown;q=1.0, text/x-markdown;q=0.9, text/html;q=0.8, text/plain;q=0.8, application/json;q=0.7, application/yaml;q=0.7, */*;q=0.1"
	case "text":
		return "text/plain;q=1.0, text/markdown;q=0.9, text/html;q=0.8, application/json;q=0.7, application/yaml;q=0.7, */*;q=0.1"
	case "html":
		return "text/html;q=1.0, application/xhtml+xml;q=0.9, text/plain;q=0.8, text/markdown;q=0.7, */*;q=0.1"
	default:
		return "*/*"
	}
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
