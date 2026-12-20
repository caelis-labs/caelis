package tuiapp

import (
	"bytes"
	"image/color"
	"strconv"
	"strings"

	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/charmbracelet/x/ansi"
	astext "github.com/yuin/goldmark/extension/ast"

	gansi "charm.land/glamour/v2/ansi"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"

	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

// narrativeMarkdown keeps Glamour's ANSI layout, but normalizes parsed link
// targets before it generates and wraps OSC 8. Normalizing the rendered output
// is too late: a UTF-8 target can already have corrupted Glamour's line layout.
// Displayed hrefs use URI encoding; link labels and other source text are intact.
type narrativeMarkdown struct {
	markdown goldmark.Markdown
	width    int
	codeBg   color.Color
	rail     color.Color
	items    renderer.Renderer
}

func newNarrativeMarkdown(options gansi.Options) *narrativeMarkdown {
	// Goldmark distinguishes explicit Markdown line breaks from soft newlines.
	// Keep explicit breaks through Glamour's paragraph layout.
	options.PreserveNewLines = true
	// Standalone list items have no document to inherit a body color from.
	items := renderer.NewRenderer(renderer.WithNodeRenderers(util.Prioritized(gansi.NewRenderer(options), 1000)))
	// Let heading text inherit the heading block rather than overriding it
	// with the document foreground on every text node.
	options.Styles.Text.Color = nil
	markdown := goldmark.New(
		goldmark.WithExtensions(extension.GFM, extension.DefinitionList),
		goldmark.WithParserOptions(parser.WithAutoHeadingID()),
	)
	// Install after extensions so their HTML renderers cannot replace Glamour's
	// table, strikethrough, and definition-list renderers.
	markdown.SetRenderer(renderer.NewRenderer(
		renderer.WithNodeRenderers(util.Prioritized(gansi.NewRenderer(options), 1000)),
	))
	return &narrativeMarkdown{markdown: markdown, items: items, width: options.WordWrap}
}

func (r *narrativeMarkdown) Render(raw string) (string, error) {
	source := []byte(raw)
	document := r.markdown.Parser().Parse(text.NewReader(source))
	var plainCode []ast.Node
	var autolinks []*ast.AutoLink
	_ = ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := node.(type) {
		case *ast.CodeBlock:
			plainCode = append(plainCode, node)
		case *ast.FencedCodeBlock:
			if lang := string(node.Language(source)); lang == "" || lexers.Get(lang) == nil {
				plainCode = append(plainCode, node)
			}
		case *ast.Text:
			if node.SoftLineBreak() && proseParagraph(node) {
				value := node.Segment.Value(source)
				start := len(source)
				source = append(source, value...)
				source = append(source, ' ')
				node.Segment = text.NewSegment(start, len(source))
				node.SetSoftLineBreak(false)
			}
		case *ast.Link:
			node.Destination = []byte(tuikit.EscapeHyperlinkURI(string(node.Destination)))
		case *ast.Image:
			node.Destination = []byte(tuikit.EscapeHyperlinkURI(string(node.Destination)))
		case *ast.AutoLink:
			autolinks = append(autolinks, node)
		}
		return ast.WalkContinue, nil
	})
	// Glamour calls lexers.Analyse for missing lexers. Give untyped code
	// an explicit plain lexer, including inside lists and quotes.
	if len(plainCode) > 0 {
		start := len(source)
		source = append(source, "plaintext"...)
		for _, node := range plainCode {
			block := ast.NewFencedCodeBlock(ast.NewTextSegment(text.NewSegment(start, len(source))))
			block.SetLines(node.Lines())
			node.Parent().ReplaceChild(node.Parent(), node, block)
		}
	}
	// Goldmark autolink values are source segments, not mutable destinations.
	// Append the complete encoded URL (including any implied protocol) and replace
	// only that node. Existing segments, including code and text, keep their offsets.
	for _, node := range autolinks {
		uri := string(node.URL(source))
		encoded := tuikit.EscapeHyperlinkURI(uri)
		if encoded == uri {
			continue
		}
		start := len(source)
		source = append(source, encoded...)
		link := ast.NewAutoLink(node.AutoLinkType, ast.NewTextSegment(text.NewSegment(start, len(source))))
		node.Parent().ReplaceChild(node.Parent(), node, link)
	}
	var out bytes.Buffer
	// Glamour's document word wrap can move indentation onto a line by
	// itself before a long code token. Render overflowing top-level code
	// directly, then hard-wrap the highlighted output in display cells.
	render := r.markdown.Renderer().Render
	for node := document.FirstChild(); node != nil; node = node.NextSibling() {
		list, ok := node.(*ast.List)
		// Leave room for a nine-digit ordered marker, separator and wide glyph.
		simple := ok && r.width >= 14 && simpleProseList(list) && r.needsWrap(list, source)
		codeBlock := node.Kind() == ast.KindFencedCodeBlock && (r.codeBg != nil || r.needsWrap(node, source))
		if !simple && !codeBlock {
			continue
		}
		before := ast.NewDocument()
		for document.FirstChild() != node {
			before.AppendChild(before, document.FirstChild())
		}
		if err := render(&out, source, before); err != nil {
			return "", err
		}
		if simple {
			if err := r.renderList(&out, source, list); err != nil {
				return "", err
			}
		} else {
			var code bytes.Buffer
			if err := render(&code, source, node); err != nil {
				return "", err
			}
			out.WriteString(r.codeLines(code.String()))
		}
		// Keep the sibling boundary used for paragraph spacing.
		boundary := ast.NewTextBlock()
		document.ReplaceChild(document, node, boundary)
		node = boundary
	}
	err := render(&out, source, document)
	return out.String(), err
}

// Glamour flows paragraphs as prose, except inside list items.
func proseParagraph(node ast.Node) bool {
	for parent := node.Parent(); parent != nil; parent = parent.Parent() {
		if parent.IsRaw() {
			return false
		}
		if parent.Kind() == ast.KindParagraph {
			return parent.Parent().Kind() != ast.KindListItem
		}
	}
	return false
}

// Keep complex lists with Glamour, including nested blocks and checkboxes.
func simpleProseList(list *ast.List) bool {
	if !list.IsTight {
		return false
	}
	for item := list.FirstChild(); item != nil; item = item.NextSibling() {
		body := item.FirstChild()
		if body == nil || body.NextSibling() != nil || body.Kind() != ast.KindTextBlock || body.Lines().Len() == 0 || body.FirstChild() == nil || body.FirstChild().Kind() == astext.KindTaskCheckBox {
			return false
		}
	}
	return true
}

func (r *narrativeMarkdown) renderList(out *bytes.Buffer, source []byte, list *ast.List) error {
	out.WriteByte('\n')
	for item, i := list.FirstChild(), list.Start; item != nil; item, i = item.NextSibling(), i+1 {
		var buf bytes.Buffer
		if err := r.items.Render(&buf, source, item); err != nil {
			return err
		}
		indent := 2
		if list.IsOrdered() {
			indent += len(strconv.Itoa(i))
		}
		line := strings.TrimSuffix(buf.String(), "\n")
		marker := ansi.Cut(line, 0, indent)
		body := ansi.TruncateLeft(line, indent, "")
		out.WriteString(marker)
		out.WriteString(strings.ReplaceAll(ansi.Wrap(body, r.width-indent, ""), "\n", "\n"+strings.Repeat(" ", indent)))
		out.WriteByte('\n')
	}
	return nil
}

// A background-only gutter keeps box drawing characters out of selections.
// Give long source lines the full width, including their original indentation.
func (r *narrativeMarkdown) codeLines(code string) string {
	wrapped := hardWrapDisplayLine(code, r.width)
	if r.codeBg == nil || r.width < 4 {
		return wrapped
	}
	body := strings.TrimSuffix(strings.TrimPrefix(wrapped, "\n"), "\n")
	return strings.Repeat(" ", r.width) + "\n" + tuikit.PaintCodeBlock(body, r.width, r.codeBg, r.rail) + "\n"
}

func (r *narrativeMarkdown) needsWrap(node ast.Node, source []byte) bool {
	if list, ok := node.(*ast.List); ok {
		for item := list.FirstChild(); item != nil; item = item.NextSibling() {
			lines := item.FirstChild().Lines()
			line := lines.At(0)
			if lines.Len() > 1 || graphemeWidth(string(line.Value(source)))+item.(*ast.ListItem).Offset > r.width {
				return true
			}
		}
		return false
	}
	for i := 0; i < node.Lines().Len(); i++ {
		line := node.Lines().At(i)
		if graphemeWidth(string(line.Value(source))) > r.width {
			return true
		}
	}
	return false
}
