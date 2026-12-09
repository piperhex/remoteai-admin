package mailbox

import (
	"bytes"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/textproto"
)

// A JSON byte can occupy six bytes as a Unicode escape. Reserve room for both alternatives and headers.
const maxMessageJSONBytes = 6 * (2*maxBodyBytes + 8*1024)

func writeMailBody(buf *bytes.Buffer, msg outgoing) error {
	buf.WriteString("MIME-Version: 1.0\r\n")
	rich, plain := "", msg.Body
	if msg.HTML != "" {
		markup, fallback := renderMailHTML(msg.HTML)
		if len(markup) > maxBodyBytes {
			return invalid()
		}
		rich = markup
		if plain == "" {
			plain = fallback
		}
	}
	if rich == "" {
		buf.WriteString("Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
		return writeQuoted(buf, plain)
	}
	w := multipart.NewWriter(buf)
	value := mime.FormatMediaType("multipart/alternative", map[string]string{"boundary": w.Boundary()})
	fmt.Fprintf(buf, "Content-Type: %s\r\n\r\n", value)
	if err := writeAlternative(w, "text/plain", plain); err != nil {
		return err
	}
	if err := writeAlternative(w, "text/html", rich); err != nil {
		return err
	}
	return w.Close()
}

func writeAlternative(w *multipart.Writer, subtype, content string) error {
	h := make(textproto.MIMEHeader)
	h.Set("Content-Type", subtype+"; charset=utf-8")
	h.Set("Content-Transfer-Encoding", "quoted-printable")
	part, err := w.CreatePart(h)
	if err != nil {
		return err
	}
	return writeQuoted(part, content)
}

func writeQuoted(dst io.Writer, content string) error {
	writer := quotedprintable.NewWriter(dst)
	if _, err := io.WriteString(writer, content); err != nil {
		return err
	}
	return writer.Close()
}
