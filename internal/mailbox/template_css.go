package mailbox

import (
	"encoding/json"
	"html"
	"regexp"
	"strconv"
	"strings"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/css"
	xhtml "golang.org/x/net/html"
)

const maxTemplateRules = 256
const templateVersion = 2

var classList = regexp.MustCompile(`^[a-zA-Z0-9_ -]+$`)
var classSelector = regexp.MustCompile(`^\.([a-zA-Z_][a-zA-Z0-9_-]{0,63})$`)
var screenWidth = regexp.MustCompile(`(?i)^(?:(?:only\s+)?screen\s+and\s*)?\(\s*max-width\s*:\s*(\d{1,4})px\s*\)$`)
var cssImage = regexp.MustCompile(`(?i)^([a-z0-9#% -]*)url\(\s*['"]?([^'"()<>\s\\]+)['"]?\s*\)([a-z0-9% /-]*)$`)
var important = regexp.MustCompile(`(?i)\s*!\s*important\s*$`)

type templateRule struct {
	Class    string `json:"class"`
	MaxWidth int    `json:"maxWidth,omitempty"`
	Style    string `json:"style"`
}

func safeDeclaration(key, value string) string {
	key = strings.ToLower(key)
	value = strings.TrimSpace(value)
	priority := ""
	if important.MatchString(value) {
		priority = " !important"
		value = important.ReplaceAllString(value, "")
	}
	if key == "background" || key == "background-image" {
		if parts := cssImage.FindStringSubmatch(value); parts != nil {
			src := mailImageSource(parts[2])
			if src == "" || strings.ContainsAny(src, `'"<>()\`) {
				return ""
			}
			return key + ":" + parts[1] + `url("` + src + `")` + parts[3] + priority
		}
		if key == "background" {
			key = "background-color"
		}
	}
	visual := templateProperty.MatchString(key) || key == "background-repeat" ||
		key == "background-position" || key == "background-size"
	if !visual || !(templateLiteral.MatchString(value) || templateRGB.MatchString(value)) {
		return ""
	}
	return key + ":" + value + priority
}

type templateCSS struct {
	rules  []templateRule
	inline []string
}

func mediaWidth(name, value string) int {
	match := screenWidth.FindStringSubmatch(strings.TrimSpace(value))
	if !strings.EqualFold(name, "@media") || match == nil {
		return -1
	}
	width, _ := strconv.Atoi(match[1])
	if width == 0 {
		return -1
	}
	return width
}

func readTemplateCSS(source string, inline bool) templateCSS {
	parser := css.NewParser(parse.NewInputString(source), inline)
	var result templateCSS
	widths := []int{0}
	var classes, declarations []string
	for len(result.rules) < maxTemplateRules {
		kind, _, data := parser.Next()
		if kind == css.ErrorGrammar {
			if parser.HasParseError() {
				continue
			}
			break
		}
		var tokens strings.Builder
		for _, token := range parser.Values() {
			tokens.Write(token.Data)
		}
		value := tokens.String()
		width := widths[len(widths)-1]
		switch kind {
		case css.BeginAtRuleGrammar:
			next := -1
			if len(widths) == 1 {
				next = mediaWidth(string(data), value)
			}
			widths = append(widths, next)
		case css.EndAtRuleGrammar:
			if len(widths) > 1 {
				widths = widths[:len(widths)-1]
			}
		case css.QualifiedRuleGrammar, css.BeginRulesetGrammar:
			if match := classSelector.FindStringSubmatch(strings.TrimSpace(string(data) + value)); match != nil {
				classes = append(classes, match[1])
			}
		case css.DeclarationGrammar:
			if width >= 0 && (inline || len(classes) > 0) {
				if decl := safeDeclaration(string(data), value); decl != "" {
					declarations = append(declarations, decl)
				}
			}
		case css.EndRulesetGrammar:
			style := strings.Join(declarations, ";")
			for _, name := range classes {
				if width >= 0 && len(declarations) > 0 && len(result.rules) < maxTemplateRules {
					result.rules = append(result.rules, templateRule{name, width, style})
				}
			}
			classes, declarations = nil, nil
		}
	}
	result.inline = declarations
	return result
}

// Carry only sanitized class declarations to the reader. The original stylesheet never enters the document.
func wrapTemplateStyles(doc *xhtml.Node, markup string) string {
	var rules []templateRule
	for n := range doc.Descendants() {
		if n.Type != xhtml.ElementNode || n.Namespace != "" || n.Data != "style" || n.FirstChild == nil {
			continue
		}
		if media := strings.TrimSpace(nodeAttr(n, "media")); media != "" && media != "screen" && media != "all" {
			continue
		}
		book := readTemplateCSS(n.FirstChild.Data, false)
		rules = append(rules, book.rules[:min(len(book.rules), maxTemplateRules-len(rules))]...)
		if len(rules) == maxTemplateRules {
			break
		}
	}
	size := 0
	for _, rule := range rules {
		size += len(rule.Style) + len(rule.Class)
	}
	if len(rules) == 0 || size > 64*1024 {
		return markup
	}
	encoded, _ := json.Marshal(rules)
	if len(encoded) > 64*1024 {
		return markup
	}
	return `<div data-mail-rules="` + html.EscapeString(string(encoded)) + `">` + markup + "</div>"
}
