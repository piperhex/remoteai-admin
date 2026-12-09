package mailbox

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/textproto"
	"strconv"
	"strings"
)

type outgoingAttachment struct {
	Name        string  `json:"name"`
	ContentType string  `json:"contentType"`
	DataBase64  *string `json:"dataBase64"`
}

type outgoingAttachments []outgoingAttachment

func (files *outgoingAttachments) UnmarshalJSON(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	token, err := decoder.Token()
	if err != nil || token != json.Delim('[') {
		return invalid()
	}
	for decoder.More() {
		if len(*files) >= maxUploadAttachments {
			return tooLarge()
		}
		var file outgoingAttachment
		if err := decoder.Decode(&file); err != nil {
			return invalid()
		}
		*files = append(*files, file)
	}
	_, err = decoder.Token()
	return err
}

// Validate the entire submission before connecting to SMTP. Reuse the validated encoding for MIME.
func attachmentSizes(files []outgoingAttachment) ([]int, error) {
	if len(files) > maxUploadAttachments {
		return nil, tooLarge()
	}
	sizes := make([]int, len(files))
	left := int64(maxUploadBytes)
	for i, file := range files {
		if !validOutgoingFilename(file.Name) || len(file.ContentType) > 255 || file.DataBase64 == nil {
			return nil, invalid()
		}
		value := *file.DataBase64
		if len(value) > base64.StdEncoding.EncodedLen(int(left)) {
			return nil, tooLarge()
		}
		if strings.ContainsAny(value, "\r\n") {
			return nil, invalid()
		}
		n, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(value)))
		if err != nil {
			return nil, invalid()
		}
		if n > left {
			return nil, tooLarge()
		}
		sizes[i] = int(n)
		left -= n
	}
	return sizes, nil
}

func writeAttachedBody(buf *bytes.Buffer, msg outgoing) error {
	sizes, err := attachmentSizes(msg.Attachments)
	if err != nil {
		return err
	}
	header, contents, err := primaryMailBody(msg)
	if err != nil {
		return err
	}
	w := multipart.NewWriter(buf)
	buf.WriteString("MIME-Version: 1.0\r\nContent-Type: ")
	buf.WriteString(mime.FormatMediaType("multipart/mixed", map[string]string{"boundary": w.Boundary()}))
	buf.WriteString("\r\n\r\n")
	part, err := w.CreatePart(header)
	if err != nil {
		return err
	}
	if _, err = part.Write(contents); err != nil {
		return err
	}
	for n, file := range msg.Attachments {
		if err := writeAttachedFile(w, file, sizes[n]); err != nil {
			return err
		}
	}
	return w.Close()
}

func writeAttachedFile(w *multipart.Writer, file outgoingAttachment, size int) error {
	headers := make(textproto.MIMEHeader)
	headers.Set("Content-Type", attachmentType(file.ContentType))
	headers.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
		"filename": file.Name, "size": strconv.Itoa(size),
	}))
	headers.Set("Content-Transfer-Encoding", "base64")
	part, err := w.CreatePart(headers)
	if err != nil {
		return err
	}
	const lineLength = 76
	data := *file.DataBase64
	for len(data) > 0 {
		n := min(lineLength, len(data))
		if _, err := io.WriteString(part, data[:n]+"\r\n"); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}
