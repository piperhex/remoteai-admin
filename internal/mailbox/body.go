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

func bodyPart(root *imap.BodyStructure) textPart {
	var candidate textPart
	if root == nil {
		return candidate
	}
	root.Walk(func(path []int, p *imap.BodyStructure) bool {
		if strings.EqualFold(p.Disposition, "attachment") || p.Params["name"] != "" || p.DispositionParams["filename"] != "" {
			return false
		}
		if p.MIMEType == "multipart" {
			return true
		}
		if p.MIMEType != "text" {
			return false
		}
		if (p.MIMESubType == "plain" && (candidate.part == nil || candidate.part.MIMESubType != "plain")) ||
			(p.MIMESubType == "html" && candidate.part == nil) {
			candidate = textPart{p, path}
		}
		return false
	})
	return candidate
}

func readBody(c *client.Client, m *imap.Message) (string, bool, error) {
	selected := bodyPart(m.BodyStructure)
	if selected.part == nil {
		return "", false, nil
	}
	section := &imap.BodySectionName{
		BodyPartName: imap.BodyPartName{Path: selected.path}, Peek: true, Partial: []int{0, maxEncodedBytes},
	}
	part, err := fetchOne(c, m.Uid, imap.FetchUid, section.FetchItem())
	if err != nil {
		return "", false, err
	}
	body := part.GetBody(section)
	if body == nil {
		return "", false, unavailable()
	}
	return decodePart(body, selected.part)
}

func decodePart(body io.Reader, part *imap.BodyStructure) (string, bool, error) {
	reader := io.LimitReader(body, maxEncodedBytes)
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
	truncated := len(data) > maxBodyBytes || part.Size > maxEncodedBytes
	if err != nil && !truncated {
		return "", false, unavailable()
	}
	if len(data) > maxBodyBytes {
		data = data[:maxBodyBytes]
	}
	value := strings.ToValidUTF8(string(data), "�")
	if part.MIMESubType == "html" {
		value = htmlText(value)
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
