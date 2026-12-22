package client

import (
	"testing"

	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

func TestRenderReceiptFacts(t *testing.T) {
	d := digest.Of([]byte("synthetic"))
	b := renderBinding{renderSelection: renderSelection{AttemptID: ids.New(), NodeID: ids.New(), DispatchBoot: d, PromptID: "11002200-abcd-4545-8080-abcdef124567"}, GraphDigest: d, WorksetDigest: d}
	h := renderHistory{Binding: b, BindingDigest: renderDigest(b)}
	observation := renderObservation{BindingDigest: h.BindingDigest, PreviousDigest: h.head(), SourceDigest: d, AttemptID: b.AttemptID,
		NodeID: b.NodeID, PromptID: b.PromptID, GraphDigest: d, WorksetDigest: d, Boot: "same_boot", Phase: "dispatched"}
	save := func(o renderObservation) RenderReceipt { return RenderReceipt{Observation: o, Digest: renderDigest(o)} }
	for _, tc := range []struct {
		phase, boot, want string
		ack               bool
	}{
		{"dispatched", "same_boot", "unresolved", false},
		{"dispatched", "same_boot", "submitted", true},
		{"running", "same_boot", "observed", true},
		{"unresolved", "unknown_boot", "unresolved", true},
		{"unresolved", "changed_boot", "unresolved", true},
		{"render_failed", "same_boot", "rejected", true},
	} {
		view, o := h, observation
		o.Phase, o.Boot, o.Acknowledged = tc.phase, tc.boot, tc.ack
		if changed, err := view.compare(save(o), ""); err != nil || !changed {
			t.Fatal(tc, err)
		}
		if got := view.status(true, false); got.State != tc.want || got.TechnicalQA != "unknown" || got.Execution != "unknown" {
			t.Fatal(tc, got)
		}
		next := o
		next.Phase, next.Boot = "running", "same_boot"
		next.Acknowledged = !o.Acknowledged
		if _, err := view.compare(save(next), ""); errcode.CodeOf(err) != errcode.IdempotencyConflict {
			t.Fatal("conflicting predecessor accepted", err)
		}
		if o.Boot == "changed_boot" || o.Phase == "render_failed" {
			next.PreviousDigest, next.Acknowledged = view.head(), true
			if _, err := view.compare(save(next), ""); errcode.CodeOf(err) != errcode.IdempotencyConflict {
				t.Fatal("late observation replaced rejection or boot change", err)
			}
		}
	}
	observation.Phase = "candidate"
	observation.ImageSHA, observation.RecordSHA = d.Hex(), d.Hex()
	for _, boot := range []string{"unknown_boot", "changed_boot", "node_or_runtime_unobserved"} {
		observation.Boot = boot
		if h.matches(save(observation)) {
			t.Fatal("candidate despite missing or changed dispatch boot", boot)
		}
	}
}
