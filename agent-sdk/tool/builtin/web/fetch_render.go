package web

import (
	"bytes"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	readability "codeberg.org/readeck/go-readability/v2"
	readabilityrender "codeberg.org/readeck/go-readability/v2/render"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/marker"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/strikethrough"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/table"
	"github.com/microcosm-cc/bluemonday"
	"golang.org/x/net/html"
)

type sectionHeading struct {
	Offset int // 0-based rune offset in rendered content
	Level  int
	Title  string
	Anchor string
}

type renderedDocument struct {
	Title    string
	Content  string
	Sections []sectionHeading
}

type domHeading struct {
	Level  int
	Title  string
	Anchor string
}

var (
	htmlIDAttrPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)
	codeLangClassPattern  = regexp.MustCompile(`^(?:(?:language|lang)-[A-Za-z0-9_+.#-]+)(?:\s+(?:language|lang)-[A-Za-z0-9_+.#-]+)*$`)
	markdownAttrIDPattern = regexp.MustCompile(`\s*\{#([A-Za-z0-9][A-Za-z0-9._:-]*)\}\s*$`)
	sanitizedHTMLPolicy   = newSanitizedHTMLPolicy()
)

func newSanitizedHTMLPolicy() *bluemonday.Policy {
	policy := bluemonday.UGCPolicy()
	policy.AllowAttrs("id").Matching(htmlIDAttrPattern).Globally()
	policy.AllowAttrs("class").Matching(codeLangClassPattern).OnElements("code", "pre")
	return policy
}

func renderFetchedDocument(meta fetchResponseMeta, rawText string, format string, fullPage bool) renderedDocument {
	if meta.kind != contentKindHTML {
		doc := renderedDocument{Content: rawText}
		if isMarkdownResponse(meta) {
			doc.Sections = extractMarkdownSections(rawText, nil)
			if len(doc.Sections) > 0 && doc.Sections[0].Level == 1 {
				doc.Title = doc.Sections[0].Title
			}
		}
		return doc
	}
	return renderHTMLDocument(rawText, meta.finalURL, format, fullPage)
}

func isMarkdownResponse(meta fetchResponseMeta) bool {
	if meta.mimeType == "text/markdown" || meta.mimeType == "text/x-markdown" {
		return true
	}
	u, err := url.Parse(meta.finalURL)
	if err != nil {
		return false
	}
	lowerPath := strings.ToLower(u.Path)
	return strings.HasSuffix(lowerPath, ".md") || strings.HasSuffix(lowerPath, ".markdown")
}

func renderHTMLDocument(input string, finalURL string, format string, fullPage bool) renderedDocument {
	doc, err := html.Parse(strings.NewReader(input))
	if err != nil || doc == nil {
		return renderHTMLFallback(input, finalURL, format)
	}

	pageTitle := extractHTMLTitle(doc)
	baseURL := resolveBaseURL(finalURL, doc)

	var target *html.Node
	title := pageTitle
	if fullPage {
		target = extractFullBodyHTML(doc)
	} else {
		var articleTitle string
		target, articleTitle = extractMainHTML(doc, baseURL)
		title = firstNonEmptyString(articleTitle, pageTitle)
	}
	if target == nil {
		return renderHTMLFallback(input, finalURL, format)
	}

	stripNonContentNodes(target)
	domHeadings := collectDOMHeadings(target)

	switch format {
	case "text":
		content := strings.TrimSpace(readabilityrender.InnerText(target))
		return renderedDocument{
			Title:    title,
			Content:  content,
			Sections: matchPlainTextSections(content, domHeadings),
		}
	case "html":
		resolveRelativeHTMLURLs(target, baseURL)
		var buf bytes.Buffer
		if err := html.Render(&buf, target); err != nil {
			return renderHTMLFallback(input, finalURL, format)
		}
		sanitized := strings.TrimSpace(sanitizedHTMLPolicy.Sanitize(buf.String()))
		return renderedDocument{
			Title:    title,
			Content:  sanitized,
			Sections: extractHTMLTextSections(sanitized, domHeadings),
		}
	default:
		markdown, convErr := convertHTMLNodeToMarkdown(target, baseURL)
		if convErr != nil {
			content := strings.TrimSpace(readabilityrender.InnerText(target))
			return renderedDocument{
				Title:    title,
				Content:  content,
				Sections: matchPlainTextSections(content, domHeadings),
			}
		}
		content := strings.TrimSpace(markdown)
		return renderedDocument{
			Title:    title,
			Content:  content,
			Sections: extractMarkdownSections(content, domHeadings),
		}
	}
}

func renderHTMLFallback(input string, finalURL string, format string) renderedDocument {
	switch format {
	case "html":
		return renderedDocument{Content: strings.TrimSpace(sanitizedHTMLPolicy.Sanitize(input))}
	case "text":
		return renderedDocument{Content: strings.TrimSpace(html.UnescapeString(bluemonday.StrictPolicy().Sanitize(input)))}
	default:
		conv := newMarkdownConverter()
		if markdown, err := conv.ConvertString(input, converter.WithDomain(finalURL)); err == nil {
			return renderedDocument{
				Content:  strings.TrimSpace(markdown),
				Sections: extractMarkdownSections(strings.TrimSpace(markdown), nil),
			}
		}
		return renderedDocument{Content: strings.TrimSpace(html.UnescapeString(bluemonday.StrictPolicy().Sanitize(input)))}
	}
}

func newMarkdownConverter() *converter.Converter {
	return converter.NewConverter(
		converter.WithPlugins(
			base.NewBasePlugin(),
			commonmark.NewCommonmarkPlugin(
				commonmark.WithHeadingStyle(commonmark.HeadingStyleATX),
				commonmark.WithCodeBlockFence("```"),
				commonmark.WithListEndComment(false),
			),
			strikethrough.NewStrikethroughPlugin(),
			table.NewTablePlugin(
				table.WithNewlineBehavior(table.NewlineBehaviorPreserve),
				table.WithHeaderPromotion(true),
				table.WithCellPaddingBehavior(table.CellPaddingBehaviorMinimal),
				table.WithSpanCellBehavior(table.SpanBehaviorEmpty),
			),
			technicalDocsMarkdownPlugin{},
		),
	)
}

// technicalDocsMarkdownPlugin keeps intraword underscores (such as snake_case and
// CONSTANT_NAME identifiers in prose) unescaped, matching CommonMark intraword
// emphasis rules so symbols remain readable and searchable verbatim.
type technicalDocsMarkdownPlugin struct{}

func (technicalDocsMarkdownPlugin) Name() string { return "technical-docs" }

func (technicalDocsMarkdownPlugin) Init(conv *converter.Converter) error {
	conv.Register.TextTransformer(func(_ converter.Context, content string) string {
		return stripIntrawordUnderscoreEscapeMarkers(content)
	}, converter.PriorityLate+50)
	return nil
}

func stripIntrawordUnderscoreEscapeMarkers(s string) string {
	markerByte := byte(marker.MarkerEscaping)
	if strings.IndexByte(s, markerByte) < 0 {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == markerByte && i+1 < len(s) && s[i+1] == '_' {
			prev := prevNonMarkerRune(s[:i], markerByte)
			next := nextNonMarkerRune(s[i+2:], markerByte)
			if isIdentRune(prev) && isIdentRune(next) {
				out.WriteByte('_')
				i += 2
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func prevNonMarkerRune(prefix string, markerByte byte) rune {
	for len(prefix) > 0 {
		r, w := utf8.DecodeLastRuneInString(prefix)
		prefix = prefix[:len(prefix)-w]
		if w == 1 && byte(r) == markerByte {
			continue
		}
		return r
	}
	return 0
}

func nextNonMarkerRune(suffix string, markerByte byte) rune {
	for len(suffix) > 0 {
		r, w := utf8.DecodeRuneInString(suffix)
		suffix = suffix[w:]
		if w == 1 && byte(r) == markerByte {
			continue
		}
		return r
	}
	return 0
}

func isIdentRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func convertHTMLNodeToMarkdown(node *html.Node, baseURL string) (string, error) {
	conv := newMarkdownConverter()
	out, err := conv.ConvertNode(node, converter.WithDomain(baseURL))
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func extractFullBodyHTML(doc *html.Node) *html.Node {
	if body := findFirstElement(doc, func(n *html.Node) bool { return n.Data == "body" }); body != nil {
		return cloneHTMLNode(body)
	}
	return cloneHTMLNode(doc)
}

func extractMainHTML(doc *html.Node, baseURL string) (*html.Node, string) {
	mainCandidate := findMainContentNode(doc)

	clonedForReadability := cloneHTMLNode(doc)
	stripNonContentNodes(clonedForReadability)
	parsedBase, _ := url.Parse(baseURL)
	parser := readability.NewParser()
	parser.KeepClasses = true
	parser.CharThresholds = 200
	article, err := parser.ParseDocument(clonedForReadability, parsedBase)

	var articleNode *html.Node
	var articleTitle string
	if err == nil && article.Node != nil {
		articleNode = article.Node
		articleTitle = strings.TrimSpace(article.Title())
	}

	if mainCandidate != nil {
		if articleNode == nil || readabilityDroppedTechnicalContent(mainCandidate, articleNode) {
			return mainCandidate, articleTitle
		}
		return articleNode, articleTitle
	}
	if articleNode != nil {
		return articleNode, articleTitle
	}
	fallback := extractFullBodyHTML(doc)
	stripChromeNodes(fallback)
	return fallback, articleTitle
}

func findMainContentNode(doc *html.Node) *html.Node {
	node := findFirstElement(doc, func(n *html.Node) bool {
		return n.Data == "main" || strings.EqualFold(getAttr(n, "role"), "main")
	})
	if node == nil {
		return nil
	}
	cloned := cloneHTMLNode(node)
	stripNonContentNodes(cloned)
	stripChromeNodes(cloned)
	if strings.TrimSpace(readabilityrender.InnerText(cloned)) == "" {
		return nil
	}
	return cloned
}

// readabilityDroppedTechnicalContent detects when Mozilla Readability heuristics
// trimmed API tables, code blocks, or a substantial portion of an explicit <main>
// technical reference container.
func readabilityDroppedTechnicalContent(mainNode, articleNode *html.Node) bool {
	if countElements(mainNode, "h1") > 0 && countElements(articleNode, "h1") == 0 {
		return true
	}
	mainTables := countElements(mainNode, "table")
	articleTables := countElements(articleNode, "table")
	if mainTables > 0 && articleTables < mainTables {
		return true
	}
	mainPres := countElements(mainNode, "pre")
	articlePres := countElements(articleNode, "pre")
	if mainPres > 0 && articlePres < mainPres {
		return true
	}
	mainTextLen := len(strings.TrimSpace(readabilityrender.InnerText(mainNode)))
	articleTextLen := len(strings.TrimSpace(readabilityrender.InnerText(articleNode)))
	if mainTextLen > 0 && articleTextLen*2 < mainTextLen {
		return true
	}
	return false
}

func resolveBaseURL(finalURL string, doc *html.Node) string {
	baseParsed, err := url.Parse(finalURL)
	if err != nil {
		return finalURL
	}
	baseEl := findFirstElement(doc, func(n *html.Node) bool {
		return n.Data == "base" && strings.TrimSpace(getAttr(n, "href")) != ""
	})
	if baseEl == nil {
		return baseParsed.String()
	}
	href, err := url.Parse(strings.TrimSpace(getAttr(baseEl, "href")))
	if err != nil {
		return baseParsed.String()
	}
	return baseParsed.ResolveReference(href).String()
}

func extractHTMLTitle(doc *html.Node) string {
	titleEl := findFirstElement(doc, func(n *html.Node) bool { return n.Data == "title" })
	if titleEl == nil {
		return ""
	}
	return normalizeInlineWhitespace(nodePlainText(titleEl))
}

func stripNonContentNodes(root *html.Node) {
	if root == nil {
		return
	}
	if root.Type == html.ElementNode && len(root.Attr) > 0 {
		filtered := root.Attr[:0]
		for _, attr := range root.Attr {
			if isUnsafeURLAttr(attr.Key, attr.Val) {
				continue
			}
			filtered = append(filtered, attr)
		}
		root.Attr = filtered
	}
	for child := root.FirstChild; child != nil; {
		next := child.NextSibling
		if child.Type == html.ElementNode {
			switch child.Data {
			case "script", "style", "noscript", "template", "iframe", "object", "embed":
				root.RemoveChild(child)
				child = next
				continue
			}
		}
		stripNonContentNodes(child)
		child = next
	}
}

func isUnsafeURLAttr(key, val string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if k != "href" && k != "src" && k != "action" && k != "formaction" {
		return false
	}
	// Strip ASCII control characters and whitespace before inspecting scheme.
	cleaned := strings.Map(func(r rune) rune {
		if r <= 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, val)
	lower := strings.ToLower(cleaned)
	return strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "vbscript:") || strings.HasPrefix(lower, "data:")
}

func stripChromeNodes(root *html.Node) {
	if root == nil {
		return
	}
	for child := root.FirstChild; child != nil; {
		next := child.NextSibling
		if child.Type == html.ElementNode {
			switch child.Data {
			case "nav", "aside", "footer":
				root.RemoveChild(child)
				child = next
				continue
			}
			role := strings.ToLower(strings.TrimSpace(getAttr(child, "role")))
			if role == "navigation" || role == "complementary" || role == "contentinfo" {
				root.RemoveChild(child)
				child = next
				continue
			}
		}
		stripChromeNodes(child)
		child = next
	}
}

func resolveRelativeHTMLURLs(root *html.Node, baseURL string) {
	baseParsed, err := url.Parse(baseURL)
	if err != nil || baseParsed.Scheme == "" || baseParsed.Host == "" {
		return
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			for i := range n.Attr {
				key := n.Attr[i].Key
				if (n.Data == "a" && key == "href") || (n.Data == "img" && key == "src") {
					raw := strings.TrimSpace(n.Attr[i].Val)
					if raw == "" {
						continue
					}
					parsed, parseErr := url.Parse(raw)
					if parseErr != nil {
						continue
					}
					scheme := strings.ToLower(parsed.Scheme)
					if scheme == "javascript" || scheme == "vbscript" || scheme == "data" {
						continue
					}
					n.Attr[i].Val = baseParsed.ResolveReference(parsed).String()
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
}

func collectDOMHeadings(root *html.Node) []domHeading {
	var headings []domHeading
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if level := htmlHeadingLevel(n.Data); level > 0 {
				title := cleanHeadingTitle(nodePlainText(n))
				if title != "" {
					headings = append(headings, domHeading{
						Level:  level,
						Title:  title,
						Anchor: extractHeadingAnchor(n),
					})
				}
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return headings
}

func extractHeadingAnchor(heading *html.Node) string {
	if id := sanitizeAnchorID(getAttr(heading, "id")); id != "" {
		return id
	}
	// Check anchor descendants: <a id="...">, <a name="...">, or self-link <a href="#id">.
	var found string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if found != "" {
			return
		}
		if n.Type == html.ElementNode {
			if id := sanitizeAnchorID(getAttr(n, "id")); id != "" {
				found = id
				return
			}
			if n.Data == "a" {
				if name := sanitizeAnchorID(getAttr(n, "name")); name != "" {
					found = name
					return
				}
				href := strings.TrimSpace(getAttr(n, "href"))
				if strings.HasPrefix(href, "#") {
					if id := sanitizeAnchorID(strings.TrimPrefix(href, "#")); id != "" {
						found = id
						return
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(heading)
	if found != "" {
		return found
	}
	// Check immediate semantic section container if this heading is its first heading.
	if parent := heading.Parent; parent != nil && parent.Type == html.ElementNode {
		switch parent.Data {
		case "section", "article", "div":
			if id := sanitizeAnchorID(getAttr(parent, "id")); id != "" && isFirstHeadingInParent(parent, heading) {
				return id
			}
		}
	}
	return ""
}

func isFirstHeadingInParent(parent, heading *html.Node) bool {
	for c := parent.FirstChild; c != nil; c = c.NextSibling {
		if c == heading {
			return true
		}
		if c.Type == html.ElementNode && htmlHeadingLevel(c.Data) > 0 {
			return false
		}
	}
	return false
}

func sanitizeAnchorID(raw string) string {
	id := strings.TrimSpace(raw)
	if id == "" || strings.HasPrefix(id, "readability-") {
		return ""
	}
	if decoded, err := url.PathUnescape(id); err == nil && decoded != "" {
		id = decoded
	}
	return id
}

func htmlHeadingLevel(tag string) int {
	switch tag {
	case "h1":
		return 1
	case "h2":
		return 2
	case "h3":
		return 3
	case "h4":
		return 4
	case "h5":
		return 5
	case "h6":
		return 6
	default:
		return 0
	}
}

func extractMarkdownSections(content string, domHeadings []domHeading) []sectionHeading {
	var sections []sectionHeading
	domIdx := 0
	inFence := false
	var fenceChar byte
	fenceLen := 0

	runeOffset := 0
	pos := 0
	for pos <= len(content) {
		lineEnd := strings.IndexByte(content[pos:], '\n')
		var line string
		var nextPos int
		if lineEnd < 0 {
			line = content[pos:]
			nextPos = len(content) + 1
		} else {
			line = content[pos : pos+lineEnd]
			nextPos = pos + lineEnd + 1
		}
		trimmed := strings.TrimSpace(line)

		if ch, count, ok := parseFenceLine(trimmed); ok {
			if !inFence {
				inFence = true
				fenceChar = ch
				fenceLen = count
			} else if ch == fenceChar && count >= fenceLen && strings.TrimSpace(trimmed[count:]) == "" {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
		} else if !inFence {
			if level, rawTitle, ok := parseMarkdownATXHeading(trimmed); ok {
				title, explicitAnchor := parseMarkdownHeadingTitleAndAnchor(rawTitle)
				anchor := explicitAnchor
				if anchor == "" && len(domHeadings) > 0 {
					anchor, domIdx = matchDOMHeadingAnchor(title, domHeadings, domIdx)
				}
				if anchor == "" && len(domHeadings) == 0 {
					anchor = slugifyHeading(title)
				}
				if title != "" {
					sections = append(sections, sectionHeading{
						Offset: runeOffset,
						Level:  level,
						Title:  title,
						Anchor: anchor,
					})
				}
			}
		}

		runeOffset += utf8.RuneCountInString(line)
		if lineEnd >= 0 {
			runeOffset++ // '\n'
		}
		pos = nextPos
	}
	return sections
}

func parseFenceLine(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	count := 0
	for count < len(trimmed) && trimmed[count] == ch {
		count++
	}
	if count < 3 {
		return 0, 0, false
	}
	return ch, count, true
}

func parseMarkdownATXHeading(trimmed string) (int, string, bool) {
	if !strings.HasPrefix(trimmed, "#") {
		return 0, "", false
	}
	level := 0
	for level < len(trimmed) && level < 6 && trimmed[level] == '#' {
		level++
	}
	if level == 0 || level >= len(trimmed) || (trimmed[level] != ' ' && trimmed[level] != '\t') {
		return 0, "", false
	}
	title := strings.TrimSpace(trimmed[level:])
	title = strings.TrimRight(title, "#")
	title = strings.TrimSpace(title)
	return level, title, title != ""
}

func parseMarkdownHeadingTitleAndAnchor(rawTitle string) (string, string) {
	anchor := ""
	title := rawTitle
	if match := markdownAttrIDPattern.FindStringSubmatchIndex(title); match != nil {
		anchor = title[match[2]:match[3]]
		title = strings.TrimSpace(title[:match[0]])
	}
	// Strip markdown links inside headings (such as permalink "[#](https://...#anchor)")
	// while capturing a fragment anchor if present.
	cleaned, linkAnchor := stripMarkdownHeadingLinks(title)
	if anchor == "" && linkAnchor != "" {
		anchor = linkAnchor
	}
	return cleanHeadingTitle(cleaned), anchor
}

func stripMarkdownHeadingLinks(s string) (string, string) {
	var out strings.Builder
	anchor := ""
	for i := 0; i < len(s); {
		if s[i] == '[' {
			closeBracket := strings.IndexByte(s[i+1:], ']')
			if closeBracket >= 0 {
				labelEnd := i + 1 + closeBracket
				if labelEnd+1 < len(s) && s[labelEnd+1] == '(' {
					closeParen := strings.IndexByte(s[labelEnd+2:], ')')
					if closeParen >= 0 {
						label := s[i+1 : labelEnd]
						dest := strings.TrimSpace(s[labelEnd+2 : labelEnd+2+closeParen])
						if anchor == "" {
							if hash := strings.LastIndexByte(dest, '#'); hash >= 0 && hash+1 < len(dest) {
								anchor = sanitizeAnchorID(dest[hash+1:])
							}
						}
						trimmedLabel := strings.TrimSpace(label)
						if trimmedLabel != "#" && trimmedLabel != "¶" && trimmedLabel != "§" {
							out.WriteString(label)
						}
						i = labelEnd + 2 + closeParen + 1
						continue
					}
				}
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String(), anchor
}

func matchDOMHeadingAnchor(title string, domHeadings []domHeading, startIdx int) (string, int) {
	want := normalizeHeadingKey(title)
	if want == "" {
		return "", startIdx
	}
	for i := startIdx; i < len(domHeadings); i++ {
		if normalizeHeadingKey(domHeadings[i].Title) == want {
			return domHeadings[i].Anchor, i + 1
		}
	}
	for i := 0; i < startIdx && i < len(domHeadings); i++ {
		if normalizeHeadingKey(domHeadings[i].Title) == want {
			return domHeadings[i].Anchor, startIdx
		}
	}
	return "", startIdx
}

func matchPlainTextSections(content string, domHeadings []domHeading) []sectionHeading {
	if len(domHeadings) == 0 || content == "" {
		return nil
	}
	var sections []sectionHeading
	headingIdx := 0
	runeOffset := 0
	pos := 0
	for pos <= len(content) && headingIdx < len(domHeadings) {
		lineEnd := strings.IndexByte(content[pos:], '\n')
		var line string
		var nextPos int
		if lineEnd < 0 {
			line = content[pos:]
			nextPos = len(content) + 1
		} else {
			line = content[pos : pos+lineEnd]
			nextPos = pos + lineEnd + 1
		}
		key := normalizeHeadingKey(line)
		if key != "" {
			for look := headingIdx; look < len(domHeadings) && look < headingIdx+4; look++ {
				if normalizeHeadingKey(domHeadings[look].Title) == key {
					sections = append(sections, sectionHeading{
						Offset: runeOffset,
						Level:  domHeadings[look].Level,
						Title:  domHeadings[look].Title,
						Anchor: domHeadings[look].Anchor,
					})
					headingIdx = look + 1
					break
				}
			}
		}
		runeOffset += utf8.RuneCountInString(line)
		if lineEnd >= 0 {
			runeOffset++
		}
		pos = nextPos
	}
	return sections
}

func extractHTMLTextSections(sanitizedHTML string, domHeadings []domHeading) []sectionHeading {
	if len(domHeadings) == 0 || sanitizedHTML == "" {
		return nil
	}
	var sections []sectionHeading
	searchByte := 0
	for _, h := range domHeadings {
		byteIdx := -1
		if h.Anchor != "" {
			needle := `id="` + h.Anchor + `"`
			if rel := strings.Index(sanitizedHTML[searchByte:], needle); rel >= 0 {
				byteIdx = searchByte + rel
			}
		}
		if byteIdx < 0 && h.Title != "" {
			if rel := strings.Index(sanitizedHTML[searchByte:], html.EscapeString(h.Title)); rel >= 0 {
				byteIdx = searchByte + rel
			} else if rel := strings.Index(sanitizedHTML[searchByte:], h.Title); rel >= 0 {
				byteIdx = searchByte + rel
			}
		}
		if byteIdx >= 0 {
			sections = append(sections, sectionHeading{
				Offset: utf8.RuneCountInString(sanitizedHTML[:byteIdx]),
				Level:  h.Level,
				Title:  h.Title,
				Anchor: h.Anchor,
			})
			searchByte = byteIdx + 1
		}
	}
	return sections
}

func cleanHeadingTitle(s string) string {
	s = normalizeInlineWhitespace(s)
	s = strings.TrimRight(s, " #¶§")
	s = strings.TrimLeft(s, "#¶§ ")
	return strings.TrimSpace(s)
}

func normalizeHeadingKey(s string) string {
	s = strings.ReplaceAll(s, "`", "")
	s = strings.ReplaceAll(s, "*", "")
	s = strings.ReplaceAll(s, "_", "")
	return strings.ToLower(cleanHeadingTitle(s))
}

func slugifyHeading(title string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(title)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			prevDash = false
		case r == '-' || r == '_' || unicode.IsSpace(r):
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

func cloneHTMLNode(n *html.Node) *html.Node {
	if n == nil {
		return nil
	}
	copied := &html.Node{
		Type:      n.Type,
		DataAtom:  n.DataAtom,
		Data:      n.Data,
		Namespace: n.Namespace,
	}
	if len(n.Attr) > 0 {
		copied.Attr = make([]html.Attribute, len(n.Attr))
		copy(copied.Attr, n.Attr)
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		copied.AppendChild(cloneHTMLNode(c))
	}
	return copied
}

func findFirstElement(root *html.Node, match func(*html.Node) bool) *html.Node {
	if root == nil {
		return nil
	}
	if root.Type == html.ElementNode && match(root) {
		return root
	}
	for c := root.FirstChild; c != nil; c = c.NextSibling {
		if found := findFirstElement(c, match); found != nil {
			return found
		}
	}
	return nil
}

func countElements(root *html.Node, tag string) int {
	if root == nil {
		return 0
	}
	count := 0
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == tag {
			count++
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return count
}

func getAttr(n *html.Node, key string) string {
	if n == nil {
		return ""
	}
	for _, attr := range n.Attr {
		if strings.EqualFold(attr.Key, key) {
			return attr.Val
		}
	}
	return ""
}

func nodePlainText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
			return
		}
		if cur.Type == html.ElementNode && (cur.Data == "script" || cur.Data == "style") {
			return
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func normalizeInlineWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
