package contain_test

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/contain"
)

func TestDo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		fn   func()
		want string
	}{
		{"returns", func() {}, ""},
		{"value", func() { panic("boom") }, "panic: boom"},
		{"error", func() { panic(io.ErrUnexpectedEOF) }, "panic: unexpected EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			err := contain.Do(slog.New(slog.NewTextHandler(&out, nil)), "test work", tc.fn)
			if tc.want == "" {
				if err != nil || out.Len() != 0 {
					t.Fatalf("err = %v, log = %q, want neither", err, out.String())
				}
				return
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			for _, want := range []string{"test work", "contain_test.go"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("log lacks %q: %s", want, out.String())
				}
			}
		})
	}
}

func TestPanicErrorUnwraps(t *testing.T) {
	t.Parallel()
	err := contain.Do(slog.New(slog.DiscardHandler), "test work", func() { panic(io.ErrUnexpectedEOF) })
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("errors.Is(%v, io.ErrUnexpectedEOF) = false", err)
	}
}
