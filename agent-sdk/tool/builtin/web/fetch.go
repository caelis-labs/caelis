package web

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/internal/toolpresentation"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/argparse"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/names"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/toolutil"
)

const FetchToolName = names.WebFetch

const (
	defaultFetchTimeout     = 30 * time.Second
	maxFetchTimeout         = 120 * time.Second
	defaultMaxResponseBytes = 5 * 1024 * 1024
)

type FetchConfig struct {
	Client              *http.Client
	AllowPrivateNetwork bool
	MaxResponseBytes    int64
	DefaultMaxChars     int
	MaxChars            int
	MaxExcerptBytes     int
}

type FetchTool struct {
	cfg    FetchConfig
	client *http.Client
}

func NewFetch(cfg FetchConfig) (*FetchTool, error) {
	if cfg.MaxResponseBytes <= 0 {
		cfg.MaxResponseBytes = defaultMaxResponseBytes
	}
	if cfg.MaxChars <= 0 {
		cfg.MaxChars = maxAllowedExcerptChars
	}
	if cfg.DefaultMaxChars <= 0 {
		cfg.DefaultMaxChars = defaultMaxExcerptChars
	}
	if cfg.DefaultMaxChars > cfg.MaxChars {
		cfg.DefaultMaxChars = cfg.MaxChars
	}
	if cfg.MaxExcerptBytes <= 0 {
		cfg.MaxExcerptBytes = defaultMaxExcerptBytes
	}
	client := fetchHTTPClient(cfg)
	return &FetchTool{cfg: cfg, client: client}, nil
}

func (t *FetchTool) Definition() tool.Definition {
	return tool.Definition{
		Name: FetchToolName,
		Description: "Fetch and read one specific http or https URL with bounded output. " +
			"Returns cleaned markdown by default (verbatim for text, JSON, YAML, XML, and source), text, or sanitized HTML. " +
			"When truncated, continue with cursor=next_cursor; remote changes fail with stale_revision. " +
			"Use find for literal lookup with context and section anchors, or full_page=true to bypass HTML article extraction. " +
			"Binaries and PDFs are reported as unsupported. This tool does not search; use WebSearch first.",
		OutputSchema: map[string]any{"type": "object"},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url": map[string]any{
					"type":        "string",
					"minLength":   1,
					"description": "Exact http or https URL to fetch (not a search query).",
				},
				"format": map[string]any{
					"type":        "string",
					"enum":        []string{"markdown", "text", "html"},
					"description": "HTML output format: markdown (default), text, or sanitized html (not raw source). Text/JSON/YAML/XML stay verbatim.",
				},
				"full_page": map[string]any{
					"type":        "boolean",
					"description": "Bypass HTML article extraction to include sidebars and full body. Defaults to false.",
				},
				"find": map[string]any{
					"type":        "string",
					"minLength":   1,
					"description": "Exact literal substring to find; returns bounded context, locations, anchors, and jump cursors.",
				},
				"cursor": map[string]any{
					"type":        "string",
					"minLength":   1,
					"description": "Continuation token from next_cursor or a find match cursor; verifies document revision.",
				},
				"max_chars": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     t.cfg.MaxChars,
					"description": fmt.Sprintf("Max characters to return (default %d, max %d).", t.cfg.DefaultMaxChars, t.cfg.MaxChars),
				},
				"timeout": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     int(maxFetchTimeout.Seconds()),
					"description": "Network timeout in seconds (default 30, max 120).",
				},
			},
			"required":             []string{"url"},
			"additionalProperties": false,
		},
	}
}

func (t *FetchTool) Call(ctx context.Context, call tool.Call) (tool.Result, error) {
	if err := ctx.Err(); err != nil {
		return tool.Result{}, err
	}
	args, err := toolutil.DecodeArgs(call)
	if err != nil {
		return tool.Result{}, err
	}
	if err := tool.RejectUnknownArgs(args, "url", "format", "full_page", "find", "cursor", "max_chars", "timeout"); err != nil {
		return tool.Result{}, err
	}
	rawURL, err := argparse.String(args, "url", true)
	if err != nil {
		return tool.Result{}, tool.WrapError(tool.ErrorCodeInvalidInput, err, err.Error())
	}
	format, err := argparse.String(args, "format", false)
	if err != nil {
		return tool.Result{}, tool.WrapError(tool.ErrorCodeInvalidInput, err, err.Error())
	}
	format, err = normalizeFetchFormat(format)
	if err != nil {
		return tool.Result{}, tool.WrapError(tool.ErrorCodeInvalidInput, err, err.Error())
	}
	fullPage, err := argparse.Bool(args, "full_page", false)
	if err != nil {
		return tool.Result{}, tool.WrapError(tool.ErrorCodeInvalidInput, err, err.Error())
	}
	findNeedle, err := argparse.String(args, "find", false)
	if err != nil {
		return tool.Result{}, tool.WrapError(tool.ErrorCodeInvalidInput, err, err.Error())
	}
	if rawFind, present := args["find"]; present && rawFind != nil && findNeedle == "" {
		return tool.Result{}, tool.NewError(tool.ErrorCodeInvalidInput, "arg \"find\" must be non-empty")
	}
	cursorRaw, err := argparse.String(args, "cursor", false)
	if err != nil {
		return tool.Result{}, tool.WrapError(tool.ErrorCodeInvalidInput, err, err.Error())
	}
	var parsedCursor *fetchCursor
	if rawCursor, present := args["cursor"]; present && rawCursor != nil {
		if strings.TrimSpace(cursorRaw) == "" {
			return tool.Result{}, invalidCursorError()
		}
		c, parseErr := parseFetchCursor(cursorRaw)
		if parseErr != nil {
			return tool.Result{}, parseErr
		}
		parsedCursor = &c
	}
	maxChars, err := argparse.Int(args, "max_chars", t.cfg.DefaultMaxChars)
	if err != nil {
		return tool.Result{}, tool.WrapError(tool.ErrorCodeInvalidInput, err, err.Error())
	}
	if maxChars <= 0 {
		return tool.Result{}, tool.NewError(tool.ErrorCodeInvalidInput, "arg \"max_chars\" must be >= 1")
	}
	if maxChars > t.cfg.MaxChars {
		maxChars = t.cfg.MaxChars
	}
	timeoutSeconds, err := argparse.Int(args, "timeout", int(defaultFetchTimeout.Seconds()))
	if err != nil {
		return tool.Result{}, tool.WrapError(tool.ErrorCodeInvalidInput, err, err.Error())
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = int(defaultFetchTimeout.Seconds())
	}
	timeout := time.Duration(timeoutSeconds) * time.Second
	if timeout > maxFetchTimeout {
		timeout = maxFetchTimeout
	}

	u, err := validateFetchURL(rawURL)
	if err != nil {
		return tool.Result{}, tool.WrapError(tool.ErrorCodeInvalidInput, err, err.Error())
	}

	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if !t.cfg.AllowPrivateNetwork {
		if err := rejectPrivateFetchTarget(fetchCtx, u); err != nil {
			return tool.Result{}, err
		}
	}

	meta, bodyText, err := t.fetch(fetchCtx, u, format)
	if err != nil {
		return tool.Result{}, err
	}

	if meta.kind == contentKindPDF || meta.kind == contentKindBinary {
		payload := unsupportedFetchPayload(meta, format)
		toolpresentation.WebFetch(ctx, u.String(), meta.finalURL, format)
		return toolutil.JSONResult(payload)
	}

	doc := renderFetchedDocument(meta, bodyText, format, fullPage)
	revision := documentRevision(format, fullPage, doc.Content)

	startOffset := 0
	if parsedCursor != nil {
		if parsedCursor.Revision != revision {
			return tool.Result{}, staleRevisionError(parsedCursor.Revision, revision)
		}
		startOffset = parsedCursor.Offset
	}

	var payload map[string]any
	if findNeedle != "" {
		found, findErr := findInDocument(
			fetchCtx, doc, meta.finalURL, revision, findNeedle,
			startOffset, defaultMaxFindMatches, maxChars, t.cfg.MaxExcerptBytes,
		)
		if findErr != nil {
			return tool.Result{}, findErr
		}
		payload = buildFindPayload(meta, doc, format, fullPage, revision, findNeedle, startOffset, found)
	} else {
		sliced := sliceDocument(doc.Content, startOffset, maxChars, t.cfg.MaxExcerptBytes)
		payload = buildReadPayload(meta, doc, format, fullPage, revision, sliced)
	}

	toolpresentation.WebFetch(ctx, u.String(), meta.finalURL, format)
	return toolutil.JSONResult(payload)
}

func unsupportedFetchPayload(meta fetchResponseMeta, format string) map[string]any {
	payload := map[string]any{
		"status":       "unsupported",
		"url":          meta.requestURL,
		"final_url":    meta.finalURL,
		"content_type": meta.contentType,
		"format":       format,
		"status_code":  meta.statusCode,
	}
	putNonEmpty(payload, "detected_type", meta.detectedType)
	if meta.kind == contentKindPDF {
		payload["message"] = "Detected a PDF document (application/pdf). WebFetch does not extract text from PDF files yet and will not return raw binary data. Use an HTML/Markdown version of the reference if available."
	} else {
		detected := firstNonEmptyString(meta.detectedType, meta.mimeType, "binary")
		payload["message"] = fmt.Sprintf("Detected unsupported binary content (%s). WebFetch only returns textual, Markdown, HTML, JSON, YAML, or XML references and will not return raw binary data.", detected)
	}
	return payload
}

func buildReadPayload(meta fetchResponseMeta, doc renderedDocument, format string, fullPage bool, revision string, sliced documentSlice) map[string]any {
	payload := map[string]any{
		"status":       "completed",
		"url":          meta.requestURL,
		"final_url":    meta.finalURL,
		"content_type": meta.contentType,
		"format":       format,
		"status_code":  meta.statusCode,
		"revision":     revision,
		"offset":       sliced.Offset,
		"end_offset":   sliced.EndOffset,
		"total_chars":  sliced.TotalChars,
		"truncated":    sliced.HasMore,
		"has_more":     sliced.HasMore,
		"content":      sliced.Content,
	}
	if fullPage {
		payload["full_page"] = true
	}
	putNonEmpty(payload, "title", doc.Title)
	if sec, ok := sectionForOffset(doc.Sections, sliced.Offset); ok {
		putNonEmpty(payload, "section", sec.Title)
		putNonEmpty(payload, "section_anchor", sec.Anchor)
		if sec.Anchor != "" {
			putNonEmpty(payload, "section_url", withURLFragment(meta.finalURL, sec.Anchor))
		}
	}
	if sliced.HasMore {
		payload["next_offset"] = sliced.EndOffset
		payload["next_cursor"] = formatFetchCursor(sliced.EndOffset, revision)
	}
	return payload
}

func buildFindPayload(
	meta fetchResponseMeta,
	doc renderedDocument,
	format string,
	fullPage bool,
	revision string,
	needle string,
	startOffset int,
	found findResult,
) map[string]any {
	matchesPayload := make([]map[string]any, 0, len(found.Matches))
	for _, m := range found.Matches {
		item := map[string]any{
			"match_index": m.MatchIndex,
			"offset":      m.Offset,
			"line":        m.Line,
			"cursor":      m.Cursor,
			"excerpt":     m.Excerpt,
		}
		putNonEmpty(item, "section", m.Section)
		putNonEmpty(item, "section_anchor", m.SectionAnchor)
		putNonEmpty(item, "section_url", m.SectionURL)
		matchesPayload = append(matchesPayload, item)
	}
	payload := map[string]any{
		"status":        "completed",
		"url":           meta.requestURL,
		"final_url":     meta.finalURL,
		"content_type":  meta.contentType,
		"format":        format,
		"status_code":   meta.statusCode,
		"revision":      revision,
		"find":          needle,
		"found":         len(found.Matches) > 0,
		"match_count":   len(found.Matches),
		"total_matches": found.TotalMatches,
		"total_chars":   found.TotalChars,
		"truncated":     found.Truncated,
		"has_more":      found.HasMore,
		"matches":       matchesPayload,
	}
	if fullPage {
		payload["full_page"] = true
	}
	putNonEmpty(payload, "title", doc.Title)
	if found.HasMore {
		payload["next_offset"] = found.NextOffset
		payload["next_cursor"] = found.NextCursor
	}
	if len(found.Matches) == 0 {
		var msg string
		switch {
		case startOffset > 0 && found.TotalMatches > 0:
			msg = fmt.Sprintf("No further literal matches for %q at or after offset %d (%d earlier match(es) exist in the document).", needle, startOffset, found.TotalMatches)
		case found.CaseFoldHits > 0:
			msg = fmt.Sprintf("No exact literal matches for %q (found %d case-insensitive match(es); retry with exact casing).", needle, found.CaseFoldHits)
		default:
			msg = fmt.Sprintf("No literal matches for %q in this document.", needle)
		}
		if meta.kind == contentKindHTML && !fullPage {
			msg += " If the symbol is in a sidebar or outside the extracted article, retry with full_page=true."
		}
		payload["message"] = msg
	}
	return payload
}

var _ tool.Tool = (*FetchTool)(nil)
