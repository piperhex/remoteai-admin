package mailbox

import (
	"strings"
	"testing"
)

func TestIncomingNotificationLayout(t *testing.T) {
	source := `<body style="background:#eeeeee"><table width="100%" cellpadding="0"><tr><td bgcolor="#203040">` +
		`<a href="https://example.test/guide"><img width="120" src="//assets.example.test/banner.png" alt="Guide"></a>` +
		`</td></tr><tr><td align="center" style="border-top:4px solid green;padding:12px">` +
		`<img src="http://assets.example.test/code.png" alt="Code"></td></tr></table></body>`
	markup, text := renderMail(source, true)
	for _, want := range []string{`style="background-color:#eeeeee"`, `width="100%" cellpadding="0"`, `bgcolor="#203040"`,
		`href="https://example.test/guide"><img src="https://assets.example.test/banner.png"`, `align="center"`,
		`border-top:4px solid green;padding:12px`, `src="https://assets.example.test/code.png"`} {
		if !strings.Contains(markup, want) {
			t.Errorf("missing %q", want)
		}
	}
	if !strings.Contains(text, "Guide") || !strings.Contains(text, "Code") {
		t.Fatal("missing plain alternative")
	}
}

func TestIncomingImagesAndStylesAreRestricted(t *testing.T) {
	source := `<img src="https://assets.example.test/pixel" width="1"><img src="file:///example" alt="Fallback">` +
		`<img src="data:image/svg+xml,sample"><img src="https://127.0.0.1/example">` +
		`<p style="background:url(file:///private);position:fixed;color:#555" onclick="sample()">Body</p>`
	markup, _ := renderMail(source, true)
	if markup != `Fallback<p style="color:#555">Body</p>` {
		t.Fatal(markup)
	}
}

func TestReceivedBackgroundAndMobileStyles(t *testing.T) {
	source := `<style>.strip{background:url(https://assets.example.test/texture.png) no-repeat}
	@media only screen and (max-width:480px){.column{display:block!important;text-align:center}}
	@media print{.column{color:red}} @font-face{src:url(https://assets.example.test/font)}</style>
	<table background="//assets.example.test/base.png" class="strip"><tr><td class="column">Guide</td></tr></table>`
	markup, _ := renderMail(source, true)
	for _, want := range []string{"data-mail-rules", "texture.png", "maxWidth&#34;:480", "display:block !important",
		`background="https://assets.example.test/base.png"`, `data-mail-class="column"`} {
		if !strings.Contains(markup, want) {
			t.Errorf("missing %s in %s", want, markup)
		}
	}
	if strings.Contains(markup, "color:red") || strings.Contains(markup, "/font") {
		t.Fatal(markup)
	}
	outgoing, _ := renderMailHTML(source)
	if strings.Contains(outgoing, "data-mail") || strings.Contains(outgoing, "background") {
		t.Fatal(outgoing)
	}
}
