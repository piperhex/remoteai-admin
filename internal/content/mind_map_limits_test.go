package content

import (
	"math"
	"testing"
)

func TestMindMapPolicyValidation(t *testing.T) {
	policy := defaultChatPolicy()
	delete(policy, "titleSettings")
	for name := range mindMapFields {
		delete(policy, name)
	}
	defaults, err := parseChatPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}
	for name, field := range mindMapFields {
		if defaults[name] != field.fallback {
			t.Fatalf("legacy %s default = %v", name, defaults[name])
		}
		for _, invalid := range []interface{}{0.0, -1.0, field.maximum + 1, 1.5, math.NaN(), "2", nil} {
			policy[name] = invalid
			if _, err := parseChatPolicy(policy); err == nil {
				t.Fatalf("accepted %s = %v", name, invalid)
			}
		}
		policy[name] = field.maximum
		if parsed, err := parseChatPolicy(policy); err != nil || parsed[name] != field.maximum {
			t.Fatal(parsed, err)
		}
	}
}

func TestMindMapEditorRoundTrip(t *testing.T) {
	_, s := policyCacheFixture(t)
	read := func(want MindMapLimits) {
		t.Helper()
		got, err := ReadMindMapLimits(t.Context(), s.deps)
		if err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	read(MindMapLimits{512, 4000, 256, 16})
	input := defaultChatPolicy()
	input["mindMapRequestMaxKiB"] = 1024
	input["mindMapNodeLimit"] = 6000
	input["mindMapAttachmentLimit"] = 512
	input["mindMapAttachmentMaxMiB"] = 32
	for range 2 {
		c, response := settingsContext(t, input)
		c.Request.URL.RawQuery = "view=configured"
		s.updateChatPolicy(c)
		if response.Code != 200 {
			t.Fatal(response.Body.String())
		}
		read(MindMapLimits{1024, 6000, 512, 32})
		for field := range mindMapFields {
			delete(input, field)
		}
		input["fileUploadMaxMb"] = 10
	}
}
