package mailbox

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http/httptest"
	"net/mail"
	"net/smtp"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	"github.com/gin-gonic/gin"
)

func TestRichMailSMTPLocalDeliveryAndIMAPRead(t *testing.T) {
	const sender = "sender@example.test"
	const html = `<p>项目 <strong>完成</strong></p><ul><li><a href="https://example.test/report">report</a></li></ul>`
	message := outgoing{Subject: "进度", To: "one@example.test,two@example.test", Body: "项目 完成", HTML: html}
	to, err := recipients(message.To)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := composeMessage(sender, to, message)
	if err != nil {
		t.Fatal(err)
	}
	local, peer := net.Pipe()
	defer local.Close()
	defer peer.Close()
	local.SetDeadline(time.Now().Add(5 * time.Second))
	captured := make(chan []byte, 1)
	go func() { captured <- acceptSubmission(peer) }()
	smtpClient, err := smtp.NewClient(local, "example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := submit(smtpClient, sender, to, wire); err != nil {
		t.Fatal(err)
	}
	delivered := <-captured
	parsed, err := mail.ReadMessage(bytes.NewReader(delivered))
	if err != nil {
		t.Fatal(err)
	}
	content, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil || content != "multipart/alternative" {
		t.Fatal(content, err)
	}
	mimeReader := multipart.NewReader(parsed.Body, params["boundary"])
	for _, expected := range []string{message.Body, html} {
		part, err := mimeReader.NextPart()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(part)
		if err != nil || string(b) != expected {
			t.Fatal(string(b), err)
		}
	}
	if _, err = mimeReader.NextPart(); err != io.EOF {
		t.Fatal("unexpected extra MIME part", err)
	}
	c := testIMAP(t)
	if err := c.Append("INBOX", nil, time.Now(), bytes.NewReader(delivered)); err != nil {
		t.Fatal(err)
	}
	page, err := listMessages(c, "INBOX", "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := readMessage(c, "INBOX", page.Messages[0].ID)
	if err != nil || got.Body != message.Body || got.HTML != html || got.Truncated {
		t.Fatal(got, err)
	}
}

func TestRichMailAllowlistAndPlainFallback(t *testing.T) {
	source := `<div style="font-weight:700;background-image:url(https://tracker.invalid/t)">Hello &amp; welcome</div>` +
		`<table><tr><td rowspan=2 style="font-style:italic">team</td></tr></table>` +
		`<img src="https://tracker.invalid/pixel" alt="Logo"><script>secret</script>` +
		`<form><input value="secret"></form><svg><title>secret</title></svg><a href="data:text/plain,bad">No</a>` +
		`<a href="mailto:team@example.test" target="_self">Email</a><a href="https://example.test/go">Go</a>`
	html, plain := renderMailHTML(source)
	for _, bad := range []string{"tracker.invalid", "data:text", "secret", "<img", "style=", "target=", "<svg", "<input"} {
		if strings.Contains(html, bad) {
			t.Fatal("unexpected markup", bad)
		}
	}
	for _, want := range []string{`<strong>Hello &amp; welcome</strong>`, `<td rowspan="2"><em>team</em></td>`,
		`<a href="mailto:team@example.test">Email</a>`, `<a href="https://example.test/go">Go</a>`, ">Logo<a>"} {
		if !strings.Contains(html, want) {
			t.Fatal(html, want)
		}
	}
	if strings.Contains(plain, "secret") || !strings.Contains(plain, "Hello & welcome") {
		t.Fatal(plain)
	}
	c := testIMAP(t)
	encoded := base64.StdEncoding.EncodeToString([]byte(source))
	data := "Subject: html\r\nContent-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n" + encoded
	if err := c.Append("INBOX", nil, time.Now(), strings.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	page, err := listMessages(c, "INBOX", "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := readMessage(c, "INBOX", page.Messages[0].ID)
	received, _ := renderMail(source, true)
	if err != nil || got.Body != plain || got.HTML != received || !got.TemplateLayout {
		t.Fatal(got, err)
	}
}

func TestOnlyDisplayMIMEPartsAreSelected(t *testing.T) {
	nested := &imap.BodyStructure{MIMEType: "multipart", MIMESubType: "alternative", Id: "<body>", Parts: []*imap.BodyStructure{
		{MIMEType: "text", MIMESubType: "plain"}, {MIMEType: "text", MIMESubType: "html"},
	}}
	related := &imap.BodyStructure{MIMEType: "multipart", MIMESubType: "related", Params: map[string]string{"start": "<body>"},
		Parts: []*imap.BodyStructure{{MIMEType: "image", MIMESubType: "png", Id: "<logo>"}, nested}}
	root := &imap.BodyStructure{MIMEType: "multipart", MIMESubType: "mixed", Parts: []*imap.BodyStructure{
		{MIMEType: "text", MIMESubType: "html", Disposition: "attachment"}, related,
		{MIMEType: "text", MIMESubType: "html", Params: map[string]string{"name": "report.html"}},
	}}
	selected := bodyParts(root, nil)
	if selected.html.part != nested.Parts[1] || selected.plain.part != nested.Parts[0] {
		t.Fatal("wrong primary MIME body")
	}
}

func TestBodyRequestsFromIMAPMultipartSubtypes(t *testing.T) {
	leaf := func(subtype, id string) []interface{} {
		return (&imap.BodyStructure{MIMEType: "text", MIMESubType: subtype, Id: id, Encoding: "7BIT"}).Format()
	}
	plain, html := leaf("plain", ""), leaf("html", "<letter>")
	for _, test := range []struct {
		name   string
		fields []interface{}
		paths  [][]int
	}{
		{"alternative", []interface{}{plain, html, "ALTERNATIVE"}, [][]int{{1}, {2}}},
		{"related root", []interface{}{plain, html, "ReLaTeD", []interface{}{"START", "<letter>"}}, [][]int{{2}}},
		{"mixed", []interface{}{plain, html, "MIXED"}, [][]int{{1}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var structure imap.BodyStructure
			if err := structure.Parse(test.fields); err != nil {
				t.Fatal(err)
			}
			requests, _ := bodyRequests(&structure)
			var paths [][]int
			for _, request := range requests {
				paths = append(paths, request.section.Path)
			}
			if !reflect.DeepEqual(paths, test.paths) {
				t.Fatalf("body sections %v, want %v", paths, test.paths)
			}
		})
	}
}

func TestSendRequestAccommodatesBothFullSizeAlternatives(t *testing.T) {
	msg := outgoing{Body: strings.Repeat("<", maxBodyBytes), HTML: strings.Repeat("<br>", maxBodyBytes/4)}
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) <= 2*maxBodyBytes {
		t.Fatal("fixture too small")
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/send", bytes.NewReader(b))
	var decoded outgoing
	if err := decodeSized(c, &decoded, maxMessageJSONBytes); err != nil || !reflect.DeepEqual(decoded, msg) {
		t.Fatal(err)
	}
	if _, err := composeMessage("sender@example.test", nil, decoded); err != nil {
		t.Fatal(err)
	}
	decoded.HTML += "x"
	if _, err := composeMessage("sender@example.test", nil, decoded); err == nil {
		t.Fatal("oversized HTML accepted")
	}
}
