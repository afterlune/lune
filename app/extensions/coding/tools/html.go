package tools

import (
	"bytes"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// Small helpers over the x/net/html node tree, used by the web tools.

var htmlSkipTags = map[string]bool{
	"script":   true,
	"style":    true,
	"noscript": true,
	"template": true,
	"svg":      true,
	"iframe":   true,
	"nav":      true,
	"footer":   true,
	"aside":    true,
}

func parseHTMLPage(body []byte, baseURL *url.URL) (title, text string, err error) {
	document, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	if titleNode := findElement(document, "title"); titleNode != nil {
		title = nodeText(titleNode)
	}
	if mainNode := findPreferredContentNode(document); mainNode != nil {
		rendered := renderHTMLMarkdown(mainNode, baseURL)
		if rendered != "" {
			return title, rendered, nil
		}
	}
	bodyNode := findElement(document, "body")
	if bodyNode == nil {
		bodyNode = document
	}
	text = renderHTMLMarkdown(bodyNode, baseURL)
	return title, text, nil
}

func findPreferredContentNode(document *html.Node) *html.Node {
	if main := findElementSkipping(document, "main", htmlSkipTags); main != nil {
		return main
	}
	return findElementSkipping(document, "article", htmlSkipTags)
}

func findElementSkipping(node *html.Node, tag string, skip map[string]bool) *html.Node {
	if node.Type == html.ElementNode {
		if skip[node.Data] {
			return nil
		}
		if node.Data == tag {
			return node
		}
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if match := findElementSkipping(child, tag, skip); match != nil {
			return match
		}
	}
	return nil
}

func renderHTMLMarkdown(root *html.Node, baseURL *url.URL) string {
	r := &markdownRenderer{baseURL: baseURL}
	r.walk(root)
	return strings.TrimSpace(r.buf.String())
}

type markdownRenderer struct {
	baseURL         *url.URL
	buf             strings.Builder
	pendingSpace    bool
	pendingNewlines int
}

func (r *markdownRenderer) breakLine(newlines int) {
	r.pendingSpace = false
	if r.buf.Len() == 0 {
		return
	}
	if newlines > r.pendingNewlines {
		r.pendingNewlines = newlines
	}
	if r.pendingNewlines > 2 {
		r.pendingNewlines = 2
	}
}

func (r *markdownRenderer) flushBeforeToken(allowLeadingSpace bool) {
	if r.pendingNewlines > 0 {
		if r.buf.Len() > 0 {
			for i := 0; i < r.pendingNewlines; i++ {
				r.buf.WriteByte('\n')
			}
		}
		r.pendingNewlines = 0
		r.pendingSpace = false
		return
	}
	if allowLeadingSpace && r.pendingSpace && r.buf.Len() > 0 {
		r.buf.WriteByte(' ')
	}
	r.pendingSpace = false
}

func (r *markdownRenderer) writeRaw(s string) {
	if s == "" {
		return
	}
	r.flushBeforeToken(true)
	r.buf.WriteString(s)
}

func (r *markdownRenderer) writeProse(s string) {
	if s == "" {
		return
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		if r.buf.Len() > 0 && r.pendingNewlines == 0 {
			r.pendingSpace = true
		}
		return
	}
	hasLeadingSpace := hasASCIIBoundarySpace(s, true)
	hasTrailingSpace := hasASCIIBoundarySpace(s, false)
	if hasLeadingSpace && r.buf.Len() > 0 && r.pendingNewlines == 0 {
		r.pendingSpace = true
	}
	r.flushBeforeToken(true)
	for i, field := range fields {
		if i > 0 {
			r.buf.WriteByte(' ')
		}
		r.buf.WriteString(field)
	}
	if hasTrailingSpace {
		r.pendingSpace = true
	}
}

func hasASCIIBoundarySpace(s string, leading bool) bool {
	if s == "" {
		return false
	}
	var b byte
	if leading {
		b = s[0]
	} else {
		b = s[len(s)-1]
	}
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

func (r *markdownRenderer) walk(node *html.Node) {
	if node == nil {
		return
	}
	if node.Type == html.TextNode {
		r.writeProse(node.Data)
		return
	}
	if node.Type != html.ElementNode {
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			r.walk(child)
		}
		return
	}
	if htmlSkipTags[node.Data] {
		return
	}
	switch node.Data {
	case "h1", "h2", "h3", "h4", "h5", "h6":
		level := int(node.Data[1] - '0')
		sub := &markdownRenderer{baseURL: r.baseURL}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			sub.walk(child)
		}
		heading := singleLineText(sub.buf.String())
		if heading != "" {
			r.breakLine(2)
			r.writeRaw(strings.Repeat("#", level) + " " + heading)
			r.breakLine(2)
		}
	case "p", "blockquote":
		r.breakLine(2)
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			r.walk(child)
		}
		r.breakLine(2)
	case "div", "section", "header", "dl", "dt", "dd", "ul", "ol", "table":
		r.breakLine(1)
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			r.walk(child)
		}
		r.breakLine(1)
	case "li":
		sub := &markdownRenderer{baseURL: r.baseURL}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			sub.walk(child)
		}
		item := strings.TrimSpace(sub.buf.String())
		if item != "" {
			r.breakLine(1)
			r.writeRaw("- " + item)
			r.breakLine(1)
		}
	case "br":
		r.breakLine(1)
	case "hr":
		r.breakLine(2)
		r.writeRaw("---")
		r.breakLine(2)
	case "pre":
		code := extractPreText(node)
		code = strings.Trim(code, "\r\n")
		if strings.TrimSpace(code) != "" {
			fence := "```"
			if strings.Contains(code, "```") {
				fence = "~~~~"
			}
			r.breakLine(2)
			r.writeRaw(fence + "\n" + code + "\n" + fence)
			r.breakLine(2)
		}
	case "code":
		inline := singleLineText(nodeTextSkipping(node, htmlSkipTags))
		if inline != "" {
			r.writeProse("`" + inline + "`")
		}
	case "a":
		r.renderLink(node)
	case "tr":
		r.renderTableRow(node)
	default:
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			r.walk(child)
		}
	}
}

func (r *markdownRenderer) renderLink(node *html.Node) {
	sub := &markdownRenderer{baseURL: r.baseURL}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		sub.walk(child)
	}
	label := singleLineText(sub.buf.String())
	resolved := resolveLinkURL(attribute(node, "href"), r.baseURL)
	switch {
	case resolved == "":
		if label != "" {
			r.writeProse(label)
		}
	case label == "" || label == resolved:
		r.writeProse(resolved)
	default:
		safeLabel := strings.NewReplacer("[", "(", "]", ")").Replace(label)
		r.writeProse("[" + safeLabel + "](" + resolved + ")")
	}
}

func (r *markdownRenderer) renderTableRow(tr *html.Node) {
	var cells []string
	for child := tr.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.ElementNode && (child.Data == "th" || child.Data == "td") {
			sub := &markdownRenderer{baseURL: r.baseURL}
			for cellChild := child.FirstChild; cellChild != nil; cellChild = cellChild.NextSibling {
				sub.walk(cellChild)
			}
			cell := singleLineText(sub.buf.String())
			cell = strings.ReplaceAll(cell, "|", "\\|")
			cells = append(cells, cell)
		}
	}
	if len(cells) == 0 {
		return
	}
	nonEmpty := false
	for _, cell := range cells {
		if cell != "" {
			nonEmpty = true
			break
		}
	}
	if !nonEmpty {
		return
	}
	r.breakLine(1)
	r.writeRaw("| " + strings.Join(cells, " | ") + " |")
	r.breakLine(1)
}

func resolveLinkURL(rawHref string, baseURL *url.URL) string {
	trimmed := strings.TrimSpace(rawHref)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "mailto:") || strings.HasPrefix(lower, "data:") {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	if !parsed.IsAbs() {
		if baseURL == nil {
			return ""
		}
		parsed = baseURL.ResolveReference(parsed)
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return ""
	}
	return parsed.String()
}

func extractPreText(node *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.ElementNode && htmlSkipTags[cur.Data] {
			return
		}
		if cur.Type == html.ElementNode && cur.Data == "br" {
			b.WriteByte('\n')
			return
		}
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
			return
		}
		for child := cur.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return strings.ReplaceAll(b.String(), "\r\n", "\n")
}

func singleLineText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func collectElements(node *html.Node, tag string, matches *[]*html.Node) {
	if node.Type == html.ElementNode && node.Data == tag {
		*matches = append(*matches, node)
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		collectElements(child, tag, matches)
	}
}

func findElement(node *html.Node, tag string) *html.Node {
	if node.Type == html.ElementNode && node.Data == tag {
		return node
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if match := findElement(child, tag); match != nil {
			return match
		}
	}
	return nil
}

func findClassElement(node *html.Node, tag, class string) *html.Node {
	if node.Type == html.ElementNode && (tag == "" || node.Data == tag) && hasClass(node, class) {
		return node
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if match := findClassElement(child, tag, class); match != nil {
			return match
		}
	}
	return nil
}

func hasClass(node *html.Node, class string) bool {
	for _, attr := range node.Attr {
		if attr.Key == "class" {
			for _, candidate := range strings.Fields(attr.Val) {
				if candidate == class {
					return true
				}
			}
		}
	}
	return false
}

func attribute(node *html.Node, name string) string {
	for _, attr := range node.Attr {
		if attr.Key == name {
			return attr.Val
		}
	}
	return ""
}

func nodeText(node *html.Node) string {
	return nodeTextSkipping(node, nil)
}

func nodeTextSkipping(node *html.Node, skip map[string]bool) string {
	var text strings.Builder
	var walk func(*html.Node)
	walk = func(current *html.Node) {
		if current.Type == html.ElementNode && skip[current.Data] {
			return
		}
		if current.Type == html.TextNode {
			text.WriteString(current.Data)
			text.WriteByte(' ')
			return
		}
		for child := current.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return strings.Join(strings.Fields(text.String()), " ")
}
