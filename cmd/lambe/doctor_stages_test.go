package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDoctorValidatesStageGraphs(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		front, want, fix string
		ok               bool
	}{
		"valid": {
			front: "stages: [{id: ship, depends_on: [lint, test]}, {id: lint, depends_on: [plan], parallel: true}, {id: test, depends_on: [plan], parallel: true, gates: {checks: [{type: shell, command: 'true'}]}}, {id: plan}]",
			want:  "(4 stages: plan, lint, test, ship)", ok: true,
		},
		"valid alias":        {front: "dag: {stages: [{id: a}]}", want: "(1 stage: a)", ok: true},
		"cycle":              {front: "stages: [{id: a, depends_on: [b]}, {id: b, depends_on: [a]}]", want: "a -> b -> a", fix: "Multi-stage workflows"},
		"missing dependency": {front: "stages: [{id: a, depends_on: [ghost]}]", want: `"ghost", which does not exist`, fix: "Multi-stage workflows"},
		"duplicate id":       {front: "stages: [{id: a}, {id: a}]", want: "more than one stage", fix: "Multi-stage workflows"},
		"empty id":           {front: "stages: [{id: ''}]", want: "has no id", fix: "Multi-stage workflows"},
		"unknown harness":    {front: "stages: [{id: a, harness: nope}]", want: `stage "a": unknown harness "nope"`, fix: "Multi-stage workflows"},
		"bad gates":          {front: "stages: [{id: a, gates: {checks: [{type: magic}]}}]", want: `unknown gate type "magic"`, fix: "Multi-stage workflows"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newDoctorFixture(t, "")
			must(t, os.WriteFile(filepath.Join(f.tracker, "WORKFLOW.md"), []byte("---\n"+tc.front+"\n---\nWork."), 0o600))
			r := doctorResult(t, diagnose(context.Background(), f.env, f.configPath), "workflow")
			if (r.Status == statusOK) != tc.ok || !strings.Contains(r.Detail, tc.want) || !strings.Contains(r.Fix, tc.fix) {
				t.Fatalf("workflow check = %+v, want ok=%v with %q", r, tc.ok, tc.want)
			}
			var out bytes.Buffer
			if err := runDoctor([]string{"-config", f.configPath}, f.env, &out); errors.Is(err, errDoctorFailed) == tc.ok {
				t.Errorf("doctor exit = %v\n%s", err, out.String())
			}
		})
	}
}

func TestDoctorChecksNamedWorkflowStages(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "workflows:\n  - {name: Review, label: review, path: REVIEW.md}\n")
	review := filepath.Join(filepath.Dir(f.configPath), "REVIEW.md")
	must(t, os.WriteFile(review, []byte("---\nstages: [{id: a, depends_on: [a]}]\n---\nx"), 0o600))
	r := doctorResult(t, diagnose(context.Background(), f.env, f.configPath), "workflow")
	if r.Status != statusFail || !strings.Contains(r.Detail, review) || !strings.Contains(r.Detail, "a -> a") {
		t.Errorf("workflow check = %+v", r)
	}
	must(t, os.WriteFile(review, []byte("---\nstages: [{id: a}]\n---\nx"), 0o600))
	if r = doctorResult(t, diagnose(context.Background(), f.env, f.configPath), "workflow"); r.Status != statusOK || !strings.Contains(r.Detail, "1 stage: a") {
		t.Errorf("workflow check = %+v", r)
	}
}
