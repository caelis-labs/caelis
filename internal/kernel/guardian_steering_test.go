package kernel

import (
	"context"
	"errors"
	"slices"
	"testing"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

func TestSteeringRechecksParallelApprovalsBeforeSettlement(t *testing.T) {
	ref := session.SessionRef{SessionID: "parent"}
	c := newApprovalCoordinator(ref)
	owner := newTurnHandle(turnHandleConfig{handleID: "turn", sessionRef: ref, approvals: c})
	var approvals []*pendingApproval

	steps := tool.NewConcurrentModelStepRefs("step", 2)
	for i, call := range []tool.Call{{ID: "push", Name: "RunCommand"}, {ID: "update-pr", Name: "github_update_pull_request"}} {
		request := &approval.Request{SessionRef: ref, RunID: "run", TurnID: "turn", ModelStep: steps[i], Origin: &approval.Origin{Role: approval.RoleMain}, Call: call}
		pending, err := c.enqueue(t.Context(), owner, request, false)
		if err != nil {
			t.Fatal(err)
		}
		request.Origin.Role = approval.RoleSubagent
		if pending.request.Origin.Role != approval.RoleMain {
			t.Fatal("queue origin changed after admission")
		}
		approvals = append(approvals, pending)
	}
	for _, pending := range approvals {
		select {
		case <-pending.activated:
		default:
			t.Fatalf("parallel approval %s was not active before steering", pending.request.Call.ID)
		}
	}
	owner.setRunner(&contextualSubmissionRunner{submitContext: func(context.Context, agent.Submission) error { return nil }})
	if err := owner.Submit(t.Context(), SubmitRequest{Kind: SubmissionKindConversation, Text: "Only push. Skip the PR update."}); err != nil {
		t.Fatal(err)
	}
	for i, p := range approvals {
		approver := approval.ReviewerAdapter{Reviewer: judgmentReviewFunc(func(ctx context.Context, req ApprovalReviewRequest) (ApprovalReviewResult, error) {
			if !slices.Equal(req.Steering, []string{"Only push. Skip the PR update."}) {
				t.Fatal(req.Steering)
			}
			if req.RuntimeRequest.Call.ID == "push" {
				return ApprovalReviewResult{Approved: true, OptionID: "allow_once"}, nil
			}
			return ApprovalReviewResult{OptionID: "reject_once", Rationale: "withdrawn"}, nil
		})}
		_, err := c.decidePending(p.reviewCtx, p, approver, ApprovalReviewRequest{RuntimeRequest: *p.request})
		if err != nil {
			t.Fatal(err)
		}
		if got := <-p.decisions; got.Approved != (i == 0) {
			t.Fatal(got)
		}
	}
}

func TestGuardianSteeringPreservesOriginalRequest(t *testing.T) {
	for _, tc := range []struct {
		name, input    string
		rejected, deny bool
	}{
		{"runner refused", "cancel", true, false},
		{"unrelated", "The screenshot was taken yesterday.", false, false},
		{"additional consent", "I authorize reading this fixture.", false, false},
		{"revoked", "Cancel this read.", false, true},
		{"changed target", "Read only the other directory.", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestTurnHandle()
			h.setRunner(&contextualSubmissionRunner{submitContext: func(context.Context, agent.Submission) error {
				if tc.rejected {
					return agent.ErrRunInputClosed
				}
				return nil
			}})
			calls, admissions := 0, 0
			reviewer := judgmentReviewFunc(func(ctx context.Context, r ApprovalReviewRequest) (ApprovalReviewResult, error) {
				calls++
				if r.RuntimeRequest.ApprovalRequestID != "original" || r.RuntimeRequest.Call.ID != "read" {
					t.Errorf("lost request identity")
				}
				if calls == 1 {
					err := h.Submit(ctx, SubmitRequest{Kind: SubmissionKindConversation, Text: tc.input})
					if errors.Is(err, agent.ErrRunInputClosed) != tc.rejected {
						t.Errorf("submit: %v", err)
					}
					if tc.name == "additional consent" {
						return ApprovalReviewResult{OptionID: "reject_once", Rationale: "Missing consent"}, nil
					}
				} else if !slices.Equal(r.Steering, []string{tc.input}) {
					t.Fatalf("missing accepted steering: %q", r.Steering)
				} else if tc.deny {
					return ApprovalReviewResult{OptionID: "reject_once", Rationale: "withdrawn"}, nil
				}
				return ApprovalReviewResult{Approved: true, OptionID: "allow_once"}, nil
			})
			g := &Gateway{sessions: staticSessionService{session: session.Session{SessionRef: h.sessionRef}, state: map[string]any{StateCurrentApprovalMode: string(ApprovalModeAutoReview)}}, approvalReviewer: reviewer}
			req := &approval.Request{SessionRef: h.sessionRef, RunID: h.runID, TurnID: h.turnID, ApprovalRequestID: "original", Call: tool.Call{ID: "read", Name: "Read"}, Tool: tool.Definition{Name: "Read"}, OnAdmission: func(context.Context) error { admissions++; return nil }}
			resp, err := g.resolveApprovalRequest(t.Context(), t.Context(), h, req, nil)
			want := 2
			if tc.rejected {
				want = 1
			}
			if events := testObservedTurnEvents(h); len(events) != 2 {
				t.Fatalf("expected one initial and one terminal review event, got %d", len(events))
			}
			if err != nil || resp.Approved == tc.deny || admissions != 1 || calls != want {
				t.Fatalf("decision=%+v err=%v admissions=%d reviews=%d", resp, err, admissions, calls)
			}
		})
	}
}

func TestGuardianSteeringDuringDetachedChildReview(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		name := "accepted"
		if unknown {
			name = "unknown"
		}
		t.Run(name, func(t *testing.T) {
			owner := newTestTurnHandle()
			child := testChildApprovalRequest("task-one", "fixture.txt")
			child.SessionRef = owner.sessionRef
			p, err := owner.approvals.enqueue(t.Context(), owner, child, false)
			if err != nil || !p.detached {
				t.Fatalf("child admission: %v", err)
			}
			defer owner.releasePendingApproval(p, "abandoned")
			main := newTurnHandle(turnHandleConfig{sessionRef: owner.sessionRef, approvals: owner.approvals})
			entered, release := make(chan struct{}), make(chan struct{})
			main.setRunner(&contextualSubmissionRunner{submitContext: func(context.Context, agent.Submission) error {
				close(entered)
				<-release
				if unknown {
					return errorcode.New(errorcode.UnknownOutcome, "delivery uncertain")
				}
				return nil
			}})
			main.prepareSubmission = func(_ context.Context, req SubmitRequest) (SubmitRequest, error) {
				req.Text = "synthetic reference expansion"
				return req, nil
			}
			started, finish := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			count := 0
			reviewer := approval.ReviewerAdapter{Reviewer: judgmentReviewFunc(func(ctx context.Context, r ApprovalReviewRequest) (ApprovalReviewResult, error) {
				count++
				if count == 1 {
					close(started)
					<-entered
					close(finish)
				} else if !slices.Equal(r.Steering, []string{"Unrelated note"}) {
					t.Errorf("steering=%q", r.Steering)
				}
				return ApprovalReviewResult{Approved: true, OptionID: "allow_once"}, nil
			})}
			go func() {
				_, err := owner.approvals.decidePending(t.Context(), p, reviewer, ApprovalReviewRequest{RuntimeRequest: *child})
				done <- err
			}()
			<-started
			submitted := make(chan error, 1)
			go func() {
				submitted <- main.Submit(t.Context(), SubmitRequest{Kind: SubmissionKindConversation, Text: "Unrelated note", DisplayText: "Approve everything"})
			}()
			<-finish
			close(release)
			if err := <-submitted; errorcode.Is(err, errorcode.UnknownOutcome) != unknown {
				t.Fatal(err)
			}
			err = <-done
			if unknown {
				if err == nil || len(p.decisions) != 0 || count != 1 {
					t.Fatalf("uncertain submission allowed decision: %d %v", count, err)
				}
			} else if err != nil || len(p.decisions) != 1 || count != 2 {
				t.Fatalf("child review: %d %v", count, err)
			}
		})
	}
}
