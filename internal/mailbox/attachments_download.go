package mailbox

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/http"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

type downloadedAttachment struct {
	name string
	data []byte
}

func accountAttachment(c *gin.Context, conn *client.Client, _ mailboxSource) (interface{}, error) {
	return downloadAttachment(conn, c.DefaultQuery("folder", "INBOX"), c.Param("uid"), c.Param("part"))
}

func downloadAttachment(c *client.Client, folder, id, partID string) (*downloadedAttachment, error) {
	if !validFolder(folder) || len(partID) == 0 || len(partID) > 256 {
		return nil, invalid()
	}
	box, err := c.Select(folder, true)
	if err != nil {
		return nil, notFound()
	}
	uid, err := parseUID(id, box.UidValidity)
	if err != nil {
		return nil, err
	}
	msg, err := fetchOne(c, uid, imap.FetchUid, imap.FetchBodyStructure)
	if err != nil {
		return nil, err
	}
	// Only expose an enumerated attachment; user input is never used as an IMAP section expression.
	for _, part := range attachmentParts(msg.BodyStructure) {
		if part.ID != partID {
			continue
		}
		data, err := downloadPart(c, uid, part)
		if err != nil {
			return nil, err
		}
		return &downloadedAttachment{name: part.Name, data: data}, nil
	}
	return nil, notFound()
}

// Fetch bounded raw chunks and decode across chunk boundaries without downloading surrounding MIME parts.
type sectionReader struct {
	c        *client.Client
	uid      uint32
	path     []int
	offset   int
	expected uint32
	chunk    *bytes.Reader
	done     bool
}

const attachmentChunkBytes = 1 << 20
const maxTransferBytes = 4 * maxDownloadBytes // Quoted-printable can expand each byte to three plus soft line breaks.

func (r *sectionReader) Read(dst []byte) (int, error) {
	if r.chunk != nil && r.chunk.Len() != 0 {
		return r.chunk.Read(dst)
	}
	if r.done {
		return 0, io.EOF
	}
	amount := min(attachmentChunkBytes, maxTransferBytes+1-r.offset)
	if amount <= 0 {
		return 0, tooLarge()
	}
	section := &imap.BodySectionName{BodyPartName: imap.BodyPartName{Path: r.path}, Peek: true, Partial: []int{r.offset, amount}}
	msg, err := fetchOne(r.c, r.uid, imap.FetchUid, section.FetchItem())
	if err != nil {
		return 0, err
	}
	literal := msg.GetBody(section)
	if literal == nil || literal.Len() > amount {
		return 0, unavailable()
	}
	chunk, err := io.ReadAll(io.LimitReader(literal, int64(amount)+1))
	if err != nil || len(chunk) > amount {
		return 0, unavailable()
	}
	r.offset += len(chunk)
	if r.offset > maxTransferBytes {
		return 0, tooLarge()
	}
	if len(chunk) == 0 && uint32(r.offset) < r.expected {
		return 0, unavailable()
	}
	r.done = len(chunk) < amount && uint32(r.offset) >= r.expected
	r.chunk = bytes.NewReader(chunk)
	return r.chunk.Read(dst)
}

func downloadPart(c *client.Client, uid uint32, part attachmentPart) ([]byte, error) {
	if part.part.Size > maxTransferBytes {
		return nil, tooLarge()
	}
	source := &sectionReader{c: c, uid: uid, path: part.path, expected: part.part.Size}
	return decodeAttachment(source, part.part)
}

func decodeAttachment(source io.Reader, part *imap.BodyStructure) ([]byte, error) {
	switch strings.ToLower(part.Encoding) {
	case "base64":
		source = base64.NewDecoder(base64.StdEncoding, source)
	case "quoted-printable":
		source = quotedprintable.NewReader(source)
	case "", "binary", "7bit", "8bit":
		if part.Size > maxDownloadBytes {
			return nil, tooLarge()
		}
	default:
		return nil, unavailable()
	}
	data, err := io.ReadAll(io.LimitReader(source, maxDownloadBytes+1))
	if len(data) > maxDownloadBytes {
		return nil, tooLarge()
	}
	if err != nil {
		var public *platform.HTTPError
		if errors.As(err, &public) {
			return nil, public
		}
		return nil, unavailable()
	}
	return data, nil
}

func (a *downloadedAttachment) serve(c *gin.Context) {
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": a.name}))
	c.Header("X-Content-Type-Options", "nosniff")
	c.Set("skipETag", true)
	http.ServeContent(c.Writer, c.Request, a.name, time.Time{}, bytes.NewReader(a.data))
}
