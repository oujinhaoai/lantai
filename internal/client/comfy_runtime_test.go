package client

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

func TestComfyOptionalBootEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, body, token string
		fail              bool
	}{
		{"absent", `{"system":{"comfyui_version":"0.47.0"}}`, "", false},
		{"system", `{"system":{"comfyui_version":"0.47.0","server_boot_id":"synthetic-boot-a"}}`, "synthetic-boot-a", false},
		{"top", `{"server_boot_id":"synthetic-boot-a","system":{"comfyui_version":"0.47.0"}}`, "synthetic-boot-a", false},
		{"both", `{"server_boot_id":"synthetic-boot-a","system":{"comfyui_version":"0.47.0","server_boot_id":"synthetic-boot-a"}}`, "synthetic-boot-a", false},
		{"conflict", `{"server_boot_id":"synthetic-boot-b","system":{"comfyui_version":"0.47.0","server_boot_id":"synthetic-boot-a"}}`, "", true},
		{"invalid", `{"system":{"comfyui_version":"0.47.0","server_boot_id":"invalid token"}}`, "", true},
		{"wrong_version", `{"system":{"comfyui_version":"0.42.5"}}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/system_stats" {
					t.Error("unexpected probe")
				}
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			c, err := newLocalComfy(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer c.http.CloseIdleConnections()
			got, err := c.verifyRuntimeVersion(t.Context(), "0.47.0")
			if (err != nil) != tc.fail {
				t.Fatal("optional evidence", got, err)
			}
			want := digest.Digest("")
			if tc.token != "" {
				want = digest.Of([]byte(tc.token))
			}
			if got != want {
				t.Fatal("unexpected boot evidence", got)
			}
		})
	}
	a, b := digest.Of([]byte("synthetic-a")), digest.Of([]byte("synthetic-b"))
	unbound := comfyJournal{}
	if err := unbound.assessComfyBoot(a); err != nil || unbound.BootEvidence != "node_unverified" || unbound.DispatchBoot != "" {
		t.Fatal("unbound runtime boot adopted")
	}
	absent := comfyJournal{NodeID: ids.New()}
	if err := absent.assessComfyBoot(a); err != nil || absent.BootEvidence != "unknown_boot" || absent.DispatchBoot != "" {
		t.Fatal("late boot invents dispatch evidence")
	}
	bound := comfyJournal{NodeID: ids.New(), DispatchBoot: a}
	if err := bound.assessComfyBoot(""); err == nil || bound.BootChanged || bound.BootEvidence != "unknown_boot" {
		t.Fatal("missing original boot accepted")
	}
	if err := bound.assessComfyBoot(a); err != nil || bound.BootEvidence != "same_boot" {
		t.Fatal("original boot cannot be observed")
	}
	if err := bound.assessComfyBoot(b); err == nil || !bound.BootChanged || bound.BootEvidence != "changed_boot" {
		t.Fatal("reboot accepted")
	}
	if err := bound.assessComfyBoot(a); err == nil || bound.BootEvidence != "changed_boot" {
		t.Fatal("discontinuity forgotten")
	}
}
