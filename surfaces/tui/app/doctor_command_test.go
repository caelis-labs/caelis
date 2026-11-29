//go:build windows

package tuiapp

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/caelis-labs/caelis/internal/controlprompt"
)

type doctorBridgeStub struct {
	interruptBridgeStub
	check func(func(string))
}

func (s *doctorBridgeStub) Doctor(_ context.Context, progress func(string)) (controlprompt.DoctorResult, error) {
	s.check(progress)
	return controlprompt.DoctorResult{Repair: &controlprompt.SandboxDoctorRepair{Detail: "Windows sandbox scratch write verified."}}, nil
}

func TestDoctorPresentsProgressBeforeCompletion(t *testing.T) {
	const warning = `Checking Windows sandbox access for C:\work. Approve the UAC prompt if repair requires elevation.`
	m := newACPEventstreamRegressionModel(t, 120, 36)
	sender := &ProgramSender{Send: func(msg tea.Msg) { m.Update(unwrapSessionViewMessage(msg)) }}
	service := &doctorBridgeStub{check: func(progress func(string)) {
		progress(warning)
		m.flushPendingViewportSync()
		if frame := m.View().Content; !strings.Contains(frame, `C:\work`) || !strings.Contains(frame, "UAC") {
			t.Fatalf("missing pre-repair notice:\n%s", frame)
		}
	}}
	result := executeLineViaControlServiceWithContextResult(t.Context(), service, sender, Submission{Text: "/doctor"}, controlprompt.New)
	if result.completion.Err != nil {
		t.Fatal(result.completion.Err)
	}
	m.flushPendingViewportSync()
	if frame := m.View().Content; !strings.Contains(frame, "scratch write verified") {
		t.Fatalf("missing repair result:\n%s", frame)
	}
}
