package chat

import (
	"reflect"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/requestmeta"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func bindRequestSource(ctx agent.Context, req *model.Request, canonical []model.Message) {
	// Only this projection can certify the observed Session history.
	req.Source = nil
	tracker := requestmeta.FromContext(ctx)
	if tracker == nil {
		return
	}
	events := tracker.Events()
	// Verify before media substitution, but bind the actual outgoing messages
	// to the complete observed event prefix, including the original media.
	projected, err := ProjectMessages(ctx, ctx.Session(), compact.PromptEventsFromLatestCompact(events))
	if err != nil || !reflect.DeepEqual(canonical, projected) {
		return
	}
	through := session.LastEventSeq(events)
	if through == 0 {
		return
	}
	prefixHash, err := requestmeta.Fingerprint(events)
	if err != nil {
		return
	}
	messagesHash, err := requestmeta.Fingerprint(req.Messages)
	if err != nil {
		return
	}
	req.Source = &model.RequestSource{
		SourceThroughSeq: through, SourcePrefixHash: prefixHash, MessagesHash: messagesHash,
	}
}
