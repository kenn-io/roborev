package streamfmt

import (
	"bytes"
	"regexp"

	"charm.land/glamour/v2/ansi"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// Match whole tags so Markdown inside attributes stays literal.
type literalTagParser struct{ parser.InlineParser }

func (p literalTagParser) Parse(parent ast.Node, block text.Reader, pc parser.Context) ast.Node {
	tag, ok := p.InlineParser.Parse(parent, block, pc).(*ast.RawHTML)
	if !ok {
		return nil
	}
	return literalTagText(parent, tag.Segments, block.Source())
}

// Keep Glamour from decoding entities and Markdown escapes across each split.
func literalTagText(parent ast.Node, segments *text.Segments, source []byte) ast.Node {
	var part text.Segment
	for i := range segments.Len() {
		part = segments.At(i)
		for j := part.Start; j < part.Stop; j++ {
			if source[j] == '&' || source[j] == '\\' {
				parent.AppendChild(parent, ast.NewTextSegment(part.WithStop(j+1)))
				part.Start = j + 1
			}
		}
		if i < segments.Len()-1 {
			parent.AppendChild(parent, ast.NewTextSegment(part))
		}
	}
	return ast.NewTextSegment(part)
}

type reviewAutoLinkParser struct{ parser.InlineParser }

var namespacePrefix = regexp.MustCompile(`^<[A-Za-z][A-Za-z0-9+.-]*(?:::[^/:<>\x00-\x20]*)+>`)

func (p reviewAutoLinkParser) Parse(parent ast.Node, block text.Reader, pc parser.Context) ast.Node {
	line, _ := block.PeekLine()
	if namespacePrefix.Match(line) {
		return nil // C++ namespaces such as <std::string>.
	}
	return p.InlineParser.Parse(parent, block, pc)
}

// Leave a line that starts with a tag such as <p> to the paragraph parser, so
// its Markdown still renders. Only <pre>, <script>, <style>, and <textarea> hold raw text.
type rawTextBlockParser struct{ parser.BlockParser }

func (p rawTextBlockParser) Open(parent ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, segment := reader.Position()
	node, state := p.BlockParser.Open(parent, reader, pc)
	if block, ok := node.(*ast.HTMLBlock); ok && block.HTMLBlockType == ast.HTMLBlockType1 {
		return node, state
	}
	reader.SetPosition(line, segment)
	return nil, parser.NoChildren
}

type literalReviewText struct{}

func (literalReviewText) Transform(doc *ast.Document, reader text.Reader, _ parser.Context) {
	preserveReviewText(doc, reader.Source())
}

// Glamour reads image descriptions and table link labels verbatim.
func verbatimCode(span *ast.CodeSpan) bool {
	inLink := false
	for n := span.Parent(); n != nil; n = n.Parent() {
		switch n.(type) {
		case *ast.Image:
			return true
		case *ast.Link:
			inLink = true
		case *extast.TableCell:
			return inLink
		}
	}
	return false
}

func preserveReviewText(parent ast.Node, source []byte) {
	for child := parent.FirstChild(); child != nil; child = child.NextSibling() {
		// Glamour unescapes HTML entities once, even inside inline code.
		if span, ok := child.(*ast.CodeSpan); ok {
			if verbatimCode(span) {
				continue
			}
			for part := span.FirstChild(); part != nil; part = part.NextSibling() {
				value := part.(*ast.Text).Value(source)
				if bytes.ContainsRune(value, '&') {
					escaped := ast.NewString(bytes.ReplaceAll(value, []byte("&"), []byte("&amp;")))
					span.ReplaceChild(span, part, escaped)
					escaped.AppendChild(escaped, part)
					part = escaped
				}
			}
			continue
		}
		block, ok := child.(*ast.HTMLBlock)
		if !ok {
			preserveReviewText(child, source)
			continue
		}
		code := ast.NewCodeBlock()
		code.SetLines(block.Lines())
		if block.HasClosure() {
			code.Lines().Append(block.ClosureLine)
		}
		parent.ReplaceChild(parent, block, code)
		child = code
	}
}

// newMarkdownRenderer keeps tags and generic types in terminal review text.
func newMarkdownRenderer(glamourStyle ansi.StyleConfig, wrapWidth int) goldmark.Markdown {
	inlines := parser.DefaultInlineParsers()
	for i, p := range inlines {
		switch p.Value {
		case parser.NewRawHTMLParser():
			inlines[i].Value = literalTagParser{parser.NewRawHTMLParser()}
		case parser.NewAutoLinkParser():
			inlines[i].Value = reviewAutoLinkParser{parser.NewAutoLinkParser()}
		}
	}
	blocks := parser.DefaultBlockParsers()
	for i, p := range blocks {
		if p.Value == parser.NewHTMLBlockParser() {
			blocks[i].Value = rawTextBlockParser{parser.NewHTMLBlockParser()}
		}
	}
	p := parser.NewParser(
		parser.WithBlockParsers(blocks...),
		parser.WithASTTransformers(util.Prioritized(literalReviewText{}, 100)),
		parser.WithInlineParsers(inlines...),
		parser.WithParagraphTransformers(parser.DefaultParagraphTransformers()...),
		parser.WithAutoHeadingID(),
	)
	r := ansi.NewRenderer(ansi.Options{Styles: glamourStyle, WordWrap: wrapWidth, PreserveNewLines: true})
	return goldmark.New(
		goldmark.WithParser(p),
		goldmark.WithExtensions(extension.GFM, extension.DefinitionList),
		goldmark.WithRenderer(renderer.NewRenderer(renderer.WithNodeRenderers(util.Prioritized(r, 100)))),
	)
}
