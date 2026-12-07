package content

import "testing"

func TestBrowserAgentProfilesRequireCompleteSafePairs(t *testing.T) {
	p := browserAgent{ID: "00112233-4455-6677-8899-aabbccddeeff", Name: "QA", Desktop: "Desktop/1.0", Mobile: "Mobile/1.0"}
	if !validAgentProfiles([]browserAgent{p}) || !validAgentProfiles([]browserAgent{}) {
		t.Fatal("valid list rejected")
	}
	if validAgentProfiles(nil) || validAgentProfiles([]browserAgent{p, p}) {
		t.Fatal("missing list or duplicate accepted")
	}
	for _, value := range []string{"", "   ", "UA\r\nX-Header: yes", "UA\x00"} {
		invalid := p
		invalid.Mobile = value
		if validAgentProfiles([]browserAgent{invalid}) {
			t.Fatalf("accepted %q", value)
		}
		invalid = p
		invalid.Desktop = value
		if validAgentProfiles([]browserAgent{invalid}) {
			t.Fatalf("accepted %q", value)
		}
	}
}
