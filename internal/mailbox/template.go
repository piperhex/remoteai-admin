package mailbox

import (
	"html"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	xhtml "golang.org/x/net/html"
)

// Only visual properties with literal values enter the reader. In particular, CSS cannot load resources.
var templateProperty = regexp.MustCompile(`^(background(-color)?|color|width|max-width|height|padding(-(top|right|bottom|left))?|margin(-(top|right|bottom|left))?|border(-(top|right|bottom|left))?(-(width|color|style))?|border-(collapse|spacing|radius)|text-(align|decoration|transform)|vertical-align|font-(size|family|style|weight)|line-height|letter-spacing|display|table-layout)$`)
var templateLiteral = regexp.MustCompile(`^[a-zA-Z0-9#.,% '"\p{Han}-]{1,160}$`)
var templateRGB = regexp.MustCompile(`(?i)^rgba?\([0-9.,% ]{1,60}\)$`)
var templateDimension = regexp.MustCompile(`^[0-9]{1,4}(\.[0-9]{1,2})?%?$`)
var rasterData = regexp.MustCompile(`(?i)^data:image/(png|jpeg|gif|webp);base64,[a-z0-9+/]+=*$`)

func templateStyle(value string) string {
	var styles []string
	for decl := range strings.SplitSeq(value, ";") {
		key, val, ok := strings.Cut(decl, ":")
		key, val = strings.ToLower(strings.TrimSpace(key)), strings.TrimSpace(val)
		if !ok || !templateProperty.MatchString(key) || !(templateLiteral.MatchString(val) || templateRGB.MatchString(val)) {
			continue
		}
		if key == "background" {
			key = "background-color"
		}
		styles = append(styles, key+":"+val)
	}
	return strings.Join(styles, ";")
}

func layoutAttributes(n *xhtml.Node) string {
	var out strings.Builder
	for _, a := range n.Attr {
		if a.Namespace != "" {
			continue
		}
		value := strings.TrimSpace(a.Val)
		switch a.Key {
		case "style":
			value = templateStyle(value)
		case "width", "height", "cellpadding", "cellspacing", "border", "size":
			if !templateDimension.MatchString(value) {
				continue
			}
		case "align", "valign", "bgcolor", "color", "face":
			if !templateLiteral.MatchString(value) {
				continue
			}
		case "role":
			if n.Data != "table" || value != "presentation" {
				continue
			}
		default:
			continue
		}
		if value != "" {
			out.WriteString(" " + a.Key + `="` + html.EscapeString(value) + `"`)
		}
	}
	return out.String()
}

func mailImageSource(value string) string {
	src := strings.TrimSpace(value)
	if rasterData.MatchString(src) {
		return src
	}
	if strings.HasPrefix(src, "//") {
		src = "https:" + src
	}
	u, err := url.Parse(src)
	if err != nil || !slices.Contains([]string{"http", "https"}, u.Scheme) ||
		u.User != nil || strings.Contains(src, "\\") || strings.IndexFunc(src, unicode.IsControl) >= 0 {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if !strings.Contains(host, ".") || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsPrivate() || !ip.IsGlobalUnicast() || ip.IsLoopback()) {
		return ""
	}
	u.Scheme = "https"
	return u.String()
}

func pixelImage(n *xhtml.Node) bool {
	for _, dim := range []string{"width", "height"} {
		if value := strings.TrimSpace(nodeAttr(n, dim)); value == "0" || value == "1" {
			return true
		}
	}
	return false
}
