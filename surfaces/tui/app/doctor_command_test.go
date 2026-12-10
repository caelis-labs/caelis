//go:build windows

package tuiapp

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/caelis-labs/caelis/internal/controlprompt"
)

type doctorBridgeStub struct {
	interruptBridgeStub
	check func(func(string))
	err   error
}

func (s *doctorBridgeStub) Doctor(_ context.Context, progress func(string)) (controlprompt.DoctorResult, error) {
	if s.err != nil {
		return controlprompt.DoctorResult{Repair: &controlprompt.SandboxDoctorRepair{Outcome: "rejected", Detail: s.err.Error()}}, s.err
	}
	s.check(progress)
	return controlprompt.DoctorResult{Repair: &controlprompt.SandboxDoctorRepair{Outcome: "committed", ProbeScope: "scratch"}}, nil
}

func TestDoctorPresentsProgressBeforeCompletion(t *testing.T) {
	const warning = `Windows needs administrator approval to repair sandbox access (UAC).`
	m := newACPEventstreamRegressionModel(t, 120, 36)
	sender := &ProgramSender{Send: func(msg tea.Msg) { m.Update(unwrapSessionViewMessage(msg)) }}
	service := &doctorBridgeStub{check: func(progress func(string)) {
		progress(warning)
		m.flushPendingViewportSync()
		if frame := m.View().Content; !strings.Contains(frame, "UAC") {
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

func TestDoctorRendersRejectedReceiptOnce(t *testing.T) {
	const failure = "The Control Host denied sandbox verification."
	m := newACPEventstreamRegressionModel(t, 120, 36)
	sender := &ProgramSender{Send: func(msg tea.Msg) { m.Update(unwrapSessionViewMessage(msg)) }}
	service := &doctorBridgeStub{err: errors.New(failure)}
	result := executeLineViaControlServiceWithContextResult(t.Context(), service, sender, Submission{Text: "/doctor"}, controlprompt.New)
	m.Update(result.completion)
	m.flushPendingViewportSync()
	frame := m.View().Content
	if strings.Count(frame, failure) != 1 || !strings.Contains(frame, "Access check") || strings.Contains(frame, "Checks passed") {
		t.Fatalf("expected one diagnosis for rejected repair:\n%s", frame)
	}
}
