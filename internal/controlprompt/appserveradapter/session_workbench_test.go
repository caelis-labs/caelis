package appserveradapter

import (
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
)

func TestSessionWorkbenchOlderHostKeepsDirectoryWithoutPins(t *testing.T) {
	// A current HTTP client has the pin method even when the Host lacks it.
	// Leave the embedded interface nil so accidental writes fail the test.
	client := struct {
		*sessionClientAdapterTestClient
		appserver.SessionPinClient
	}{sessionClientAdapterTestClient: &sessionClientAdapterTestClient{list: appserver.SessionList{
		Sessions:          []session.SessionSummary{{SessionRef: session.SessionRef{SessionID: "visible"}, Title: "listed"}},
		RunningSessionIDs: []string{"visible"}, NextCursor: "more",
	}}}
	adapter := newSessionClientAdapterForTest(t, client, &sessionClientAdapterTestParticipantClient{}, "", "cli-tui")
	page, err := adapter.ListSessionWorkbench(t.Context(), appserver.SessionWorkbenchRequest{UpdatedOrder: true, Limit: 1})
	if err != nil || page.NextCursor != "more" || len(page.Sessions) != 1 || page.Sessions[0].SessionID != "visible" || !page.Sessions[0].Active {
		t.Fatalf("legacy directory: %+v, %v", page, err)
	}
	if err := adapter.SetSessionPinned(t.Context(), "visible", true); !errorcode.Is(err, errorcode.Unsupported) {
		t.Fatalf("unsupported pin: %v", err)
	}
}
