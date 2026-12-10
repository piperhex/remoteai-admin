package mailbox

import (
	"encoding/base64"
	"io"
	"mime/quotedprintable"
	"strings"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

const maxBodyBytes = 512 * 1024
const maxEncodedBytes = 2 * maxBodyBytes

type textPart struct {
	part *imap.BodyStructure
	path []int
}

type displayParts struct{ plain, html textPart }

func bodyParts(p *imap.BodyStructure, path []int) displayParts {
	var parts displayParts
	if p == nil || strings.EqualFold(p.Disposition, "attachment") || partFilename(p) != "" {
		return parts
	}
	if p.MIMEType == "multipart" {
		// IMAP servers can use any case. go-imap preserves it for multipart subtypes.
		subtype := strings.ToLower(p.MIMESubType)
		relatedID := strings.Trim(p.Params["start"], "<>")
		for i, child := range p.Parts {
			if subtype == "related" && relatedID != "" && strings.Trim(child.Id, "<>") != relatedID {
				continue
			}
			part := bodyParts(child, append(path[:len(path):len(path)], i+1))
			if part.plain.part != nil {
				parts.plain = part.plain
			}
			if part.html.part != nil {
				parts.html = part.html
			}
			if subtype != "alternative" && (parts.plain.part != nil || parts.html.part != nil) {
				break
			}
		}
		return parts
	}
	if p.MIMEType != "text" {
		return parts
	}
	if len(path) == 0 {
		path = []int{1}
	}
	switch p.MIMESubType {
	case "plain":
		parts.plain = textPart{p, path}
	case "html":
		parts.html = textPart{p, path}
	}
	return parts
}

type displayBody struct {
	plain, html string
	truncated   bool
}

type partFetch struct {
	selected textPart
	section  *imap.BodySectionName
}

func bodyRequests(structure *imap.BodyStructure) ([]partFetch, []imap.FetchItem) {
	parts := bodyParts(structure, nil)
	var plan []partFetch
	items := []imap.FetchItem{imap.FetchUid}
	for _, part := range []textPart{parts.plain, parts.html} {
		if part.part == nil {
			continue
		}
		section := &imap.BodySectionName{
			BodyPartName: imap.BodyPartName{Path: part.path}, Peek: true, Partial: []int{0, maxEncodedBytes},
		}
		items = append(items, section.FetchItem())
		plan = append(plan, partFetch{part, section})
	}
	return plan, items
}

func readBody(c *client.Client, m *imap.Message) (displayBody, error) {
	plan, items := bodyRequests(m.BodyStructure)
	if len(plan) == 0 {
		return displayBody{}, nil
	}
	set := new(imap.SeqSet)
	set.AddNum(m.Uid)
	ch, done := make(chan *imap.Message), make(chan error, 1)
	go func() { done <- c.UidFetch(set, items, ch) }()
	var decoded bodyAlternatives
	for msg := range ch {
		for _, request := range plan {
			decoded.accept(msg, request)
		}
	}
	if err := <-done; err != nil || !decoded.found {
		return displayBody{}, unavailable()
	}
	if decoded.plain == "" {
		decoded.plain = decoded.fallback
	}
	return decoded.displayBody, nil
}

type bodyAlternatives struct {
	displayBody
	fallback string
	found    bool
}

func (b *bodyAlternatives) accept(msg *imap.Message, request partFetch) {
	reader := msg.GetBody(request.section)
	if reader == nil {
		return
	}
	content, partial, err := decodePart(reader, request.selected.part)
	if err != nil {
		// A malformed alternative can still be displayed using its valid sibling.
		b.truncated = true
		return
	}
	b.found = true
	b.truncated = b.truncated || partial
	if request.selected.part.MIMESubType != "html" {
		b.plain = content
		return
	}
	b.html, b.fallback = renderMail(content, true)
	if len(b.html) > maxBodyBytes {
		b.html = ""
		b.truncated = true
	}
	if len(b.fallback) > maxBodyBytes {
		b.fallback = validPrefix(b.fallback)
		b.truncated = true
	}
}

func validPrefix(text string) string {
	return strings.ToValidUTF8(text[:maxBodyBytes], "")
}

func decodePart(body io.Reader, part *imap.BodyStructure) (string, bool, error) {
	return decodePartPrefix(body, part, maxEncodedBytes)
}

func decodePartPrefix(body io.Reader, part *imap.BodyStructure, limit int64) (string, bool, error) {
	reader := io.LimitReader(body, limit)
	switch strings.ToLower(part.Encoding) {
	case "base64":
		reader = base64.NewDecoder(base64.StdEncoding, reader)
	case "quoted-printable":
		reader = quotedprintable.NewReader(reader)
	}
	charsetName := part.Params["charset"]
	if charsetName != "" && !strings.EqualFold(charsetName, "utf-8") {
		if decoded, err := charset.NewReaderLabel(charsetName, reader); err == nil {
			reader = decoded
		}
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxBodyBytes+1))
	truncated := len(data) > maxBodyBytes || int64(part.Size) > limit
	if err != nil && !truncated {
		return "", false, unavailable()
	}
	if len(data) > maxBodyBytes {
		data = data[:maxBodyBytes]
	}
	value := strings.ToValidUTF8(string(data), "�")
	if len(value) > maxBodyBytes {
		return validPrefix(value), true, nil
	}
	return value, truncated, nil
}

// Return text only. Linked images, scripts, style rules and remote resources are never rendered or fetched.
func htmlText(value string) string {
	tokens := html.NewTokenizer(strings.NewReader(value))
	var out strings.Builder
	hidden := 0
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			return strings.TrimSpace(out.String())
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			t := tokens.Token()
			switch t.Data {
			case "script", "style", "head", "template":
				if t.Type == html.StartTagToken {
					hidden++
				} else if t.Type == html.EndTagToken && hidden > 0 {
					hidden--
				}
			case "p", "div", "li", "br", "tr":
				if hidden == 0 {
					out.WriteByte('\n')
				}
			}
		case html.TextToken:
			if hidden == 0 {
				out.Write(tokens.Text())
			}
		}
	}
}
