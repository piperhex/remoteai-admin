package mailbox

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func fixtureAttachment(name string, data []byte) outgoingAttachment {
	encoded := base64.StdEncoding.EncodeToString(data)
	return outgoingAttachment{name, "application/octet-stream", &encoded}
}

func TestAttachmentMixedMIMERoundTrip(t *testing.T) {
	c := testIMAP(t)
	// Force multiple partial FETCH requests; the base64 stream crosses line and chunk boundaries.
	payload := bytes.Repeat([]byte{0, 0xff, 13, 10, 46, 77}, attachmentChunkBytes/6+13)
	const name = "六月 报告.bin"
	msg := outgoing{Body: "report", HTML: "<p><b>report</b></p>",
		Attachments: []outgoingAttachment{fixtureAttachment(name, payload), fixtureAttachment("empty.txt", nil)}}
	wire, err := composeMessage("test@example.test", nil, msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Append("INBOX", nil, time.Now(), bytes.NewReader(wire)); err != nil {
		t.Fatal(err)
	}
	page, err := listMessages(c, "INBOX", "")
	if err != nil {
		t.Fatal(err)
	}
	id := page.Messages[0].ID
	file, err := downloadAttachment(c, "INBOX", id, "2")
	if err != nil || file == nil || file.name != name || !bytes.Equal(file.data, payload) {
		t.Fatalf("multi-chunk attachment mismatch: %v", err)
	}
	page, err = listMessages(c, "INBOX", "")
	if err != nil || !page.Messages[0].Unread {
		t.Fatal("download changed the seen flag", err)
	}
	d, err := readMessage(c, "INBOX", id)
	if err != nil || d.Body != msg.Body || d.HTML != msg.HTML || len(d.Attachments) != 2 {
		t.Fatal(d.Attachments, err)
	}
	part := d.Attachments[0]
	if part.Name != name || part.ID != "2" || part.Size == nil || int(*part.Size) != len(payload) {
		t.Fatal(part)
	}
	f, err := downloadAttachment(c, "INBOX", id, "3")
	if err != nil || len(f.data) != 0 {
		t.Fatal("empty attachment failed", err)
	}
	for _, part := range []string{"1", "1.2", "1.MIME", "999", "0", "1\r\n"} {
		if _, err := downloadAttachment(c, "INBOX", id, part); err == nil {
			t.Fatal("unexpected downloadable part", part)
		}
	}
	if _, err := downloadAttachment(c, "INBOX", "0.1", "2"); err == nil {
		t.Fatal("unexpected stale UIDVALIDITY")
	}
}

func TestAttachmentMetadataAndQuotedPrintableDownload(t *testing.T) {
	c := testIMAP(t)
	const raw = "Subject: demo\r\nContent-Type: text/plain\r\n" +
		"Content-Disposition: attachment; filename*=utf-8''%E6%96%87.txt\r\n" +
		"Content-Transfer-Encoding: quoted-printable\r\n\r\n=E4=B8=AD=00"
	if err := c.Append("INBOX", nil, time.Now(), strings.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	page, err := listMessages(c, "INBOX", "")
	if err != nil {
		t.Fatal(err)
	}
	id := page.Messages[0].ID
	d, err := readMessage(c, "INBOX", id)
	if err != nil || d.Body != "" || len(d.Attachments) != 1 || d.Attachments[0].Size != nil {
		t.Fatal(d, err)
	}
	f, err := downloadAttachment(c, "INBOX", id, "1")
	if err != nil || f.name != "文.txt" || !bytes.Equal(f.data, []byte("中\x00")) {
		t.Fatal("quoted-printable", err)
	}
	wire := platform.JSONValue(d).(platform.JSON)
	if wire["id"] != id {
		t.Fatal("missing message identifier", wire["id"])
	}
	parts, err := json.Marshal(wire["attachments"])
	if err != nil || strings.Contains(string(parts), `"size"`) || !strings.Contains(string(parts), `"id":"1"`) {
		t.Fatalf("unexpected attachment metadata: %s %v", parts, err)
	}
	d.Attachments = attachmentList(nil)
	parts, err = json.Marshal(platform.JSONValue(d).(platform.JSON)["attachments"])
	if err != nil || string(parts) != "[]" {
		t.Fatalf("empty list = %s %v", parts, err)
	}
}

func TestAttachmentDownloadHeadersAndRanges(t *testing.T) {
	file := &downloadedAttachment{"六月.bin", []byte{0, 1, 2, 3}}
	for _, method := range []string{"GET", "HEAD"} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(method, "/download", nil)
		file.serve(c)
		_, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
		if err != nil || params["filename"] != file.name || w.Header().Get("Content-Length") != "4" ||
			w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Content-Type") != "application/octet-stream" {
			t.Fatal(w.Header(), err)
		}
		if (method == "HEAD" && w.Body.Len() != 0) || (method == "GET" && !bytes.Equal(file.data, w.Body.Bytes())) {
			t.Fatal(method)
		}
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/download", nil)
	c.Request.Header.Set("Range", "bytes=1-2")
	file.serve(c)
	if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), []byte{1, 2}) {
		t.Fatal(w.Code)
	}
}

func TestAttachmentBoundsAndNames(t *testing.T) {
	const src = "payload"
	file := fixtureAttachment("doc.txt", []byte(src))
	wire, err := composeMessage("test@example.test", nil, outgoing{Attachments: []outgoingAttachment{file}})
	if err != nil || !bytes.Contains(wire, []byte("multipart/mixed")) {
		t.Fatal("attachment-only submission", err)
	}
	for _, name := range []string{"bad\r\nname", "../report.txt", "folder\\secret.doc", "\u202eevil", ".."} {
		file.Name = name
		if _, err := attachmentSizes([]outgoingAttachment{file}); err == nil {
			t.Fatal("unsafe name", name)
		}
	}
	if name := attachmentName("..\\photos/cat.png"); name != "cat.png" {
		t.Fatal(name)
	}
	for _, value := range []string{"ab", "YQ==\n", "A===", "not?t", "bR=="} {
		file = outgoingAttachment{Name: "sample", DataBase64: &value}
		if _, err := attachmentSizes([]outgoingAttachment{file}); err == nil {
			t.Fatal("invalid encoding", value)
		}
	}
	if _, err := attachmentSizes(make([]outgoingAttachment, maxUploadAttachments+1)); err == nil {
		t.Fatal("count")
	}
	limit := fixtureAttachment("max.bin", make([]byte, maxUploadBytes))
	if _, err := attachmentSizes([]outgoingAttachment{limit}); err != nil {
		t.Fatal("valid limit", err)
	}
	if _, err := attachmentSizes([]outgoingAttachment{limit, fixtureAttachment("extra", []byte("x"))}); err == nil {
		t.Fatal("total")
	}
	if _, err := downloadPart(nil, 1, attachmentPart{part: &imap.BodyStructure{Encoding: "binary", Size: maxDownloadBytes + 1}}); err == nil {
		t.Fatal("oversized download")
	}
	// Raw section size counts MIME transfer octets. For base64 mail lacking a decoded size, omit it.
	a, _ := partAttachment(&imap.BodyStructure{MIMEType: "application", MIMESubType: "pdf", Size: 140, Encoding: "BASE64"})
	if a.Size != nil {
		t.Fatal("reported encoded size as decoded")
	}
}

func TestAttachmentJSONSizeWithRouteBodyParser(t *testing.T) {
	router := gin.New()
	const path = "/api/mailbox/accounts/:id/send"
	router.Use(platform.RequestBodyParser(path))
	router.POST(path, func(c *gin.Context) {
		var msg outgoing
		if err := decodeSized(c, &msg, maxSendJSONBytes); err != nil {
			c.AbortWithStatus(400)
			return
		}
		_, err := attachmentSizes(msg.Attachments)
		if err != nil {
			c.AbortWithStatus(400)
			return
		}
		c.Status(201)
	})
	input := outgoing{Attachments: []outgoingAttachment{fixtureAttachment("max.bin", make([]byte, maxUploadBytes))}}
	encoded, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/mailbox/accounts/fixture/send", bytes.NewReader(encoded))
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	router.ServeHTTP(w, req)
	if w.Code != 201 {
		t.Fatal(w.Code)
	}
}

func TestAttachmentHTTPRequiresAuthentication(t *testing.T) {
	router := gin.New()
	if err := Register(router, &platform.Dependencies{}); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"GET", "HEAD"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, "/api/mailbox/accounts/other/messages/1.4/attachments/2", nil))
		if w.Code != 401 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(method, w.Code, w.Header())
		}
	}
}

func TestDecodedAttachmentLimitAndMalformedEncoding(t *testing.T) {
	value := base64.StdEncoding.EncodeToString(make([]byte, maxDownloadBytes+1))
	spec := &imap.BodyStructure{Encoding: "base64"}
	if _, err := decodeAttachment(strings.NewReader(value), spec); err == nil || err.Error() != "client.mail.attachmentTooLarge" {
		t.Fatal("provider sent too many decoded bytes", err)
	}
	if _, err := decodeAttachment(strings.NewReader("bad?"), spec); err == nil {
		t.Fatal("corrupted file accepted")
	}
	spec.Encoding = "8bit"
	data, err := decodeAttachment(io.LimitReader(zeroBytes{}, maxDownloadBytes), spec)
	if err != nil || len(data) != maxDownloadBytes {
		t.Fatal("valid upper bound", len(data), err)
	}
}

type zeroBytes struct{}

func (zeroBytes) Read(b []byte) (int, error) { clear(b); return len(b), nil }

func TestAttachmentEncodingAndSafeBasenames(t *testing.T) {
	root := &imap.BodyStructure{MIMEType: "multipart", MIMESubType: "mixed", Parts: []*imap.BodyStructure{
		{MIMEType: "text", MIMESubType: "plain"},
		{MIMEType: "text", MIMESubType: "plain", DispositionParams: map[string]string{"filename*0*": "utf-8''%E6%96%87", "filename*1*": ".txt"}},
		{MIMEType: "application", MIMESubType: "pdf", Params: map[string]string{"name": "=?UTF-8?B?5paH?=.pdf"}},
		{MIMEType: "multipart", MIMESubType: "mixed", Parts: []*imap.BodyStructure{
			{MIMEType: "text", MIMESubType: "plain", Disposition: "attachment", DispositionParams: map[string]string{"filename": "..\\CON.txt"}},
		}},
	}}
	list := attachmentList(root)
	if len(list) != 3 || list[0].Name != "文.txt" || list[1].Name != "文.pdf" || list[2].Name != "_CON.txt" || list[2].ID != "4.1" {
		t.Fatal(list)
	}
	if selected := bodyParts(root.Parts[1], nil); selected.plain.part != nil {
		t.Fatal("attachment used as body")
	}
}
