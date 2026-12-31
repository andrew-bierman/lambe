// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTUIBridge(t *testing.T) {
	var queued string
	b := &tuiBridge{
		path:  filepath.Join(t.TempDir(), "live.json"),
		queue: func(title string) (string, error) { queued = title; return "t-1", nil },
	}
	var out strings.Builder
	in := strings.NewReader(`{"id":1,"op":"queue","title":"hello"}` + "\n")
	if err := b.serve(context.Background(), time.Minute, "", in, &out); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(strings.NewReader(out.String()))
	var hello bridgeHello
	var reply bridgeReply
	if err := decoder.Decode(&hello); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&reply); err != nil {
		t.Fatal(err)
	}
	if !hello.Queue || hello.Rename || hello.StallMillis != 60000 || reply.ID != 1 || reply.Task != "t-1" || queued != "hello" {
		t.Fatalf("hello %+v reply %+v queued %q", hello, reply, queued)
	}
	if got := b.handle(bridgeRequest{ID: 2, Op: "snapshot"}); !got.Missing {
		t.Fatalf("missing snapshot: %+v", got)
	}
	if got := b.handle(bridgeRequest{ID: 3, Op: "remove", Task: "t-1"}); got.Error == "" {
		t.Fatal("remove without a store action must fail")
	}
}
