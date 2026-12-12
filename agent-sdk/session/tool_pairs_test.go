package session

import (
	"slices"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
)

// Arbitrary invocation IDs are separate fields even when a provider reuses its
// call ID. Joining fields with a delimiter would collapse these two tuples.
func TestToolOccurrenceUsesExactIdentityFields(t *testing.T) {
	a := pairCall(1, "a", "x/y", "same")
	b := pairCall(2, "b", "y", "same")
	b.Tool.Execution.TurnID = "turn/x"
	b.Scope.TurnID = "turn/x"
	lateA, lateB := pairResult(4, a, "A"), pairResult(3, b, "B")
	pairs, err := PairToolFacts([]*Event{a, b, lateB, lateA})
	if err != nil || len(pairs) != 2 || pairs[0].Result != lateA || pairs[1].Result != lateB {
		t.Fatalf("distinct occurrences: %v, %v", pairs, err)
	}
	b.Tool.Execution = a.Tool.Execution
	if _, err := PairToolFacts([]*Event{a, b}); err == nil || !strings.Contains(err.Error(), "duplicate tool occurrence") {
		t.Fatalf("exact duplicate = %v", err)
	}
}

func TestToolOrderKeepsOriginalUnsequencedPositions(t *testing.T) {
	a := pairCall(0, "a", "first", "same")
	b := pairCall(0, "b", "second", "same")
	a.Message, b.Message = nil, nil
	middle := &Event{ID: "between", Type: EventTypeUser}
	events := []*Event{a, middle, b, pairResult(0, b, "B"), pairResult(0, a, "A")}
	for _, input := range [][]*Event{events, append([]*Event{nil}, events...)} {
		ordered, err := OrderToolFacts(input)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, event := range ordered {
			got = append(got, event.ID)
		}
		if !slices.Equal(got, []string{"a", "result:a", "between", "b", "result:b"}) {
			t.Fatalf("order = %q", got)
		}
	}
}

func TestToolBatchDoesNotBorrowAnotherBatchSibling(t *testing.T) {
	a := pairCall(11, "batch-a", "first", "a")
	a.Message.Parts = append(a.Message.Parts, model.NewToolUsePart("b", "Tool", []byte(`{"arg":"sensitive"}`)))
	b := pairCall(12, "batch-b", "second", "b")
	b.Message = nil
	_, err := PairToolFacts([]*Event{a, b})
	if err == nil || !strings.Contains(err.Error(), "incomplete schema-3 tool batch") ||
		!strings.Contains(err.Error(), "batch-a") || !strings.Contains(err.Error(), "11") ||
		strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("missing call should identify the first batch and position without arguments: %v", err)
	}
	b.Tool.BatchID = a.Tool.BatchID
	pairs, err := PairToolFacts([]*Event{a, nil, b})
	if err != nil || len(pairs) != 2 || pairs[1].Call.Seq != 12 || pairs[1].Call.Message != nil {
		t.Fatalf("actual sibling was lost: %+v, %v", pairs, err)
	}
}

func TestLegacyResultUsesTurnParentAndSequence(t *testing.T) {
	a := pairCall(1, "a", "", "same")
	nested := pairCall(2, "nested", "", "same")
	nested.Tool.Parent = &EventParentTool{CallID: "owner"}
	other := pairCall(3, "other", "", "same")
	other.Scope.TurnID = "other"
	later := pairCall(6, "later", "", "same")
	result := pairResult(4, a, "main")
	nestedResult := pairResult(5, nested, "nested")
	nestedResult.Tool.Parent = nested.Tool.Parent
	pairs, err := PairToolFacts([]*Event{a, nested, other, result, nestedResult, later})
	if err != nil || len(pairs) != 4 || pairs[0].Result != result || pairs[1].Result != nestedResult ||
		pairs[2].Result != nil || pairs[3].Result != nil {
		t.Fatalf("legacy matches = %+v, %v", pairs, err)
	}
}
