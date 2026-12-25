package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// Rex runs Lua 5.1, whose strings know no \u, \x or \U escape: a path with a
// character Go considers unprintable made the generated file a syntax error.
func TestCLISetupRexWritesLuaStrings(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/home/ü/rex", `"/home/ü/rex"`},
		{"/a\u3000b\u200dc", "\"/a\u3000b\u200dc\""},
		{`/q"b\s`, `"/q\"b\\s"`},
		{"/n\n1\x01\x7f", `"/n\0101\001\127"`},
	} {
		if got := luaString(tc.in); got != tc.want {
			t.Errorf("luaString(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
	dir := filepath.Join(t.TempDir(), "rex\u3000dir")
	body, err := rexShimBody(dir)
	must(t, err)
	for name, text := range map[string]string{"lambe.lua": string(body), "init.lua": rexInitBlock(dir, nil)} {
		if strings.Contains(text, `\u3000`) || !strings.Contains(text, dir) {
			t.Errorf("%s does not carry the directory verbatim:\n%s", name, text)
		}
	}
}
