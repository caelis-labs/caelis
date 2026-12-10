package controlprompt

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/httpclient"
	"github.com/caelis-labs/caelis/control/appserver/wirev1"
	"github.com/caelis-labs/caelis/control/status"
)

func TestDoctorWindowsRepairResponses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   bool
		missing bool
		denied  bool
	}{
		{name: "healthy older Host"},
		{name: "older Host requires setup", setup: true},
		{name: "current Host lost target", missing: true},
		{name: "Host denied repair", denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := status.StatusSnapshot{
				SandboxStatus: status.StatusSandbox{ResolvedBackend: "windows"},
			}
			snapshot.Configuration.Revision = 1
			snapshot.Session.ID = "selected"
			snapshot.SandboxStatus.Setup.Required = tc.setup
			raw, err := wirev1.Marshal(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/control/v1/sessions/selected/status", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(raw)
			})
			mux.HandleFunc("POST /api/control/v1/configuration/sandbox-repair", func(w http.ResponseWriter, _ *http.Request) {
				t.Error("Doctor called the unaddressed repair route")
				w.WriteHeader(http.StatusBadRequest)
			})
			if tc.denied {
				mux.HandleFunc("POST /api/control/v1/configuration/sandbox-repair-target", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":"forbidden","code":"permission_denied"}`))
				})
			}
			if tc.missing {
				mux.HandleFunc("POST /api/control/v1/configuration/sandbox-repair-target", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":"Session not found","code":"not_found"}`))
				})
			}
			host := httptest.NewServer(mux)
			defer host.Close()
			client, err := httpclient.New(httpclient.Config{
				BaseURL: host.URL, BearerToken: "fixture", Compatibility: appserver.CurrentCompatibility(),
			})
			if err != nil {
				t.Fatal(err)
			}
			report, err := RunDoctor(t.Context(), client, client, appserver.StatusRequest{SessionID: "selected"}, nil)
			if tc.denied {
				var remote *httpclient.RemoteError
				if !errors.As(err, &remote) || remote.StatusCode != http.StatusForbidden || !strings.Contains(err.Error(), "Control Host denied sandbox verification") {
					t.Fatalf("denied verification = %v", err)
				}
				if report.Repair == nil || report.Repair.ProbeScope != "" || report.Status.Session.ID != "selected" {
					t.Fatalf("denied verification lost snapshot or claimed a probe: %+v", report)
				}
				return
			}
			if tc.missing {
				var remote *httpclient.RemoteError
				if !errors.As(err, &remote) || remote.StatusCode != http.StatusNotFound || remote.Detail != "Session not found" {
					t.Fatalf("missing target error = %v", err)
				}
				return
			}
			if err != nil || report.Repair != nil || report.Status.Session.ID != "selected" {
				t.Fatalf("read-only Doctor = %+v, %v", report, err)
			}
			wantWarning := "Upgrade the Control Host to repair this Windows sandbox."
			if got := slices.Contains(report.Status.Diagnostics.Warnings, wantWarning); got != tc.setup {
				t.Fatalf("upgrade warning = %t, want %t", got, tc.setup)
			}
		})
	}
}
