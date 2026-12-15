package name

import (
	"slices"
	"testing"
)

func TestAgent(t *testing.T) {
	for in, want := range map[string]string{"@Claude-Review": "claude-review", "bot": "bot", " a_1 ": "a_1"} {
		if got, err := Agent(in); err != nil || got != want {
			t.Errorf("Agent(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "-x", "x-", "_x", "a b", "a.b", "é", "@", "#x", "a12345678901234567890123456789012345678901"} {
		if got, err := Agent(in); err == nil {
			t.Errorf("Agent(%q) = %q, want an error", in, got)
		}
	}
	if got, err := Room("#Build"); err != nil || got != "build" {
		t.Errorf("Room: %q %v", got, err)
	}
}

func TestHandle(t *testing.T) {
	for in, want := range map[string]string{"J.Doe": "j-doe", "jdoe": "jdoe", "a..b": "a-b", "...": "user", "-x-": "x",
		"abcdefghijabcdefghijabcdefghijabcdefghij-k": "abcdefghijabcdefghijabcdefghijabcdefghij"} {
		if got := Handle(in); got != want || !Valid(got) {
			t.Errorf("Handle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMentions(t *testing.T) {
	text := "Hi @Bob and @carol-, see mail@example.com and @@x.\n`@code` and\n```\n@fenced\n```\n@bob again, (@dave) @-no"
	if got := Mentions(text); !slices.Equal(got, []string{"bob", "carol", "dave"}) {
		t.Fatalf("Mentions = %v", got)
	}
}
