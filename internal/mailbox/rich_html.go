package mailbox

import (
	"html"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	xhtml "golang.org/x/net/html"
)

// Only these elements are serialized. Input attribute names and markup never enter the output directly.
var mailTags = strings.Fields("p div br hr span b strong i em u s del strike ol ul li blockquote pre code " +
	"h1 h2 h3 h4 h5 h6 table caption thead tbody tfoot tr th td a sub sup")
var hiddenTags = strings.Fields("head script style template noscript iframe frame frameset object embed " +
	"form input button select textarea video audio canvas svg math title plaintext xmp")

type renderedMail struct {
	markup, plain strings.Builder
	received      bool
}

func renderMailHTML(source string) (markup, plain string) {
	return renderMail(source, false)
}

func renderMail(source string, received bool) (markup, plain string) {
	doc, err := xhtml.Parse(strings.NewReader(source))
	if err != nil {
		return "", htmlText(source)
	}
	rendered := renderedMail{received: received}
	rendered.node(doc)
	markup = rendered.markup.String()
	if received {
		markup = wrapTemplateStyles(doc, markup)
	}
	return markup, strings.TrimSpace(rendered.plain.String())
}

func (r *renderedMail) text(text string) {
	r.markup.WriteString(html.EscapeString(text))
	r.plain.WriteString(text)
}

func (r *renderedMail) node(n *xhtml.Node) {
	if n.Type == xhtml.TextNode {
		r.text(n.Data)
		return
	}
	if n.Namespace != "" || (n.Type != xhtml.ElementNode && n.Type != xhtml.DocumentNode) ||
		slices.Contains(hiddenTags, n.Data) {
		return
	}
	if n.Data == "img" {
		alt := nodeAttr(n, "alt")
		if src := mailImageSource(nodeAttr(n, "src")); r.received && src != "" && !pixelImage(n) {
			r.markup.WriteString(`<img src="` + html.EscapeString(src) + `" alt="` + html.EscapeString(alt) + `"` + layoutAttributes(n) + ">")
			r.plain.WriteString(alt)
		} else {
			r.text(alt)
		}
		return
	}
	tag := n.Data
	attrs := safeAttributes(n)
	if r.received {
		attrs += layoutAttributes(n)
	}
	if r.received && tag == "body" && attrs != "" {
		tag = "div"
	} else if !slices.Contains(mailTags, tag) && !(r.received && (tag == "center" || tag == "font")) {
		tag = ""
	}
	if tag != "" {
		r.markup.WriteString("<" + tag + attrs + ">")
	}
	if tag == "br" || tag == "hr" {
		r.plain.WriteByte('\n')
		return
	}
	var format []string
	if !r.received {
		format = inlineFormatting(nodeAttr(n, "style"))
	}
	for _, style := range format {
		r.markup.WriteString("<" + style + ">")
	}
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		r.node(child)
	}
	for i := len(format) - 1; i >= 0; i-- {
		r.markup.WriteString("</" + format[i] + ">")
	}
	if tag == "" {
		return
	}
	r.markup.WriteString("</" + tag + ">")
	switch tag {
	case "p", "div", "tr", "li", "blockquote", "pre", "h1", "h2", "h3", "h4", "h5", "h6":
		r.plain.WriteByte('\n')
	case "td", "th":
		r.plain.WriteByte('\t')
	}
}

func nodeAttr(n *xhtml.Node, name string) string {
	for _, attr := range n.Attr {
		if attr.Namespace == "" && attr.Key == name {
			return attr.Val
		}
	}
	return ""
}

func safeAttributes(n *xhtml.Node) string {
	if n.Data == "a" {
		link := strings.TrimSpace(nodeAttr(n, "href"))
		u, err := url.Parse(link)
		if err != nil || strings.Contains(link, "\\") || strings.IndexFunc(link, unicode.IsControl) >= 0 {
			return ""
		}
		if ((u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil) ||
			(u.Scheme == "mailto" && u.Opaque != "") {
			return ` href="` + html.EscapeString(link) + `"`
		}
	}
	if n.Data != "td" && n.Data != "th" {
		return ""
	}
	var attrs string
	for _, key := range []string{"colspan", "rowspan"} {
		count, err := strconv.Atoi(nodeAttr(n, key))
		if err == nil && count >= 1 && count <= 100 {
			attrs += " " + key + `="` + strconv.Itoa(count) + `"`
		}
	}
	return attrs
}

// Editors and mail clients also represent emphasis with CSS. Normalize common forms to semantic markup.
func inlineFormatting(value string) []string {
	var result []string
	for decl := range strings.SplitSeq(strings.ToLower(value), ";") {
		name, content, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		var tag string
		switch strings.TrimSpace(name) + ":" + strings.TrimSpace(content) {
		case "font-weight:bold", "font-weight:700", "font-weight:800", "font-weight:900":
			tag = "strong"
		case "font-style:italic":
			tag = "em"
		case "text-decoration:underline", "text-decoration-line:underline":
			tag = "u"
		case "text-decoration:line-through", "text-decoration-line:line-through":
			tag = "s"
		}
		if tag != "" && !slices.Contains(result, tag) {
			result = append(result, tag)
		}
	}
	return result
}
