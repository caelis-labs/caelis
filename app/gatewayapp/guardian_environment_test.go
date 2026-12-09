package gatewayapp

import (
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
)

func TestGuardianEnvironmentMatchesPlatformCapabilities(t *testing.T) {
	for _, platform := range []struct{ os, shell string }{
		{"windows", "Windows PowerShell (powershell.exe)"},
		{"windows", "PowerShell 7 (pwsh.exe)"},
		{"linux", "bash"},
		{"darwin", "bash"},
	} {
		for _, network := range []sandbox.Network{sandbox.NetworkEnabled, sandbox.NetworkDisabled} {
			t.Run(platform.os+"/"+platform.shell+"/"+string(network), func(t *testing.T) {
				text := guardianEnvironmentContextForOS(platform.os, network, platform.shell)
				if !strings.Contains(text, "<shell>"+platform.shell+"</shell>") {
					t.Fatalf("environment missing shell %q: %s", platform.shell, text)
				}
				if platform.os == "windows" {
					networkPolicy := "enabled; MXC loopback depends on Windows host support"
					if network == sandbox.NetworkDisabled {
						networkPolicy = "disabled with MXC; available with the restricted token"
					}
					for _, want := range []string{"$env:TMPDIR", "<network>" + networkPolicy + "</network>", "Read and Grep use the file tools"} {
						if !strings.Contains(text, want) {
							t.Fatalf("environment missing %q: %s", want, text)
						}
					}
				} else {
					if strings.Contains(text, "Windows") || strings.Contains(text, "PowerShell") || strings.Contains(text, "$env:") {
						t.Fatalf("Windows capabilities leaked into %s: %s", platform.os, text)
					}
					if !strings.Contains(text, "<network>"+string(network)+"</network>") {
						t.Fatalf("network intent changed: %s", text)
					}
				}
			})
		}
	}
	if strings.Contains(guardianPolicyPrompt(), "PowerShell") || strings.Contains((guardianQueryTool{name: "RunCommand"}).Definition().Description, "PowerShell") {
		t.Fatal("platform capability escaped the environment context")
	}
}

func TestGuardianEnvironmentReachesModelWithoutOpeningSandbox(t *testing.T) {
	service, active := newApprovalReviewerTestSession(t, t.Context())
	llm := &approvalReviewerFakeModel{responses: []string{`{"option_id":"allow_once"}`}}
	reviewer := newGuardianApprovalApprover(service)
	reviewer.queryNetwork = sandbox.NetworkDisabled
	result, err := reviewer.Decide(t.Context(), approvalReviewerTestRequest(active, llm, "inspect", nil))
	if err != nil || !result.Approved {
		t.Fatalf("decision=%+v error=%v", result, err)
	}
	requests := llm.Requests()
	if len(requests) != 1 {
		t.Fatalf("provider calls=%d", len(requests))
	}
	text := model.NewMessage(model.RoleSystem, requests[0].Instructions...).TextContent()
	if !strings.Contains(text, guardianEnvironmentContext(sandbox.NetworkDisabled)) {
		t.Fatalf("model instructions omitted environment: %s", text)
	}
}
