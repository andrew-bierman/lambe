// SPDX-License-Identifier: GPL-3.0-or-later

package symphony

import "testing"

func TestTruncate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		text  string
		limit int
		want  string
	}{
		{name: "short", text: "short", limit: 10, want: "short"},
		{name: "cut at boundary", text: "hello world", limit: 5, want: "hello\n[truncated]"},
		{name: "mid emoji", text: "a😀b", limit: 3, want: "a\n[truncated]"},
		{name: "mid euro", text: "a€b", limit: 2, want: "a\n[truncated]"},
		{name: "trailing invalid", text: "a\xff\xffb", limit: 3, want: "a\n[truncated]"},
		{name: "interior invalid", text: "a\xffbcde", limit: 4, want: "abc\n[truncated]"},
		{name: "invalid then valid", text: "a\xff\xc3\xa9X", limit: 4, want: "aé\n[truncated]"},
		{name: "invalid then euro", text: "\xff\xe2\x82\xacX", limit: 4, want: "€\n[truncated]"},
		{name: "zero limit", text: "hello", limit: 0, want: "\n[truncated]"},
	} {
		if got := truncate(tc.text, tc.limit); got != tc.want {
			t.Errorf("%s: truncate(%q, %d) = %q, want %q", tc.name, tc.text, tc.limit, got, tc.want)
		}
	}
}

func TestStageTemplate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, prompt, want string
	}{
		{name: "body only", body: "  body  ", prompt: "", want: "body"},
		{name: "prompt only", body: "", prompt: "  prompt  ", want: "prompt"},
		{name: "both", body: "  a ", prompt: " b  ", want: "a\n\nb"},
		{name: "both empty", body: "  ", prompt: " ", want: ""},
	} {
		if got := stageTemplate(tc.body, tc.prompt); got != tc.want {
			t.Errorf("%s: stageTemplate(%q, %q) = %q, want %q", tc.name, tc.body, tc.prompt, got, tc.want)
		}
	}
}
