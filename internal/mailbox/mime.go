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
	header, contents, err := primaryMailBody(msg)
	if err != nil {
		return err
	}
	buf.WriteString("MIME-Version: 1.0\r\n")
	for key, values := range header {
		fmt.Fprintf(buf, "%s: %s\r\n", key, values[0])
	}
	buf.WriteString("\r\n")
	_, err = buf.Write(contents)
	return err
}

func primaryMailBody(msg outgoing) (textproto.MIMEHeader, []byte, error) {
	rich, plain := "", msg.Body
	if msg.HTML != "" {
		markup, fallback := renderMailHTML(msg.HTML)
		if len(markup) > maxBodyBytes {
			return nil, nil, invalid()
		}
		rich = markup
		if plain == "" {
			plain = fallback
		}
	}
	h := make(textproto.MIMEHeader)
	var contents bytes.Buffer
	if rich == "" {
		h.Set("Content-Type", "text/plain; charset=utf-8")
		h.Set("Content-Transfer-Encoding", "quoted-printable")
		err := writeQuoted(&contents, plain)
		return h, contents.Bytes(), err
	}
	w := multipart.NewWriter(&contents)
	h.Set("Content-Type", mime.FormatMediaType("multipart/alternative", map[string]string{"boundary": w.Boundary()}))
	if err := writeAlternative(w, "text/plain", plain); err != nil {
		return nil, nil, err
	}
	if err := writeAlternative(w, "text/html", rich); err != nil {
		return nil, nil, err
	}
	err := w.Close()
	return h, contents.Bytes(), err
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
