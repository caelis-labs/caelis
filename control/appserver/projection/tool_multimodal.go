package projection

import (
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
)

// Project selected results from their bounded model-visible parts. Code Mode
// child calls may have those parts without any rawOutput summary.
func projectedMultimodalToolResultContent(message *model.Message, fact *session.EventTool) []eventstream.ToolCallContent {
	if message == nil {
		return nil
	}
	results := message.ToolResults()
	if len(results) != 1 {
		return nil
	}
	var hasImage, hasJSON bool
	for _, part := range results[0].Content {
		if part.Kind == model.PartKindMedia && part.Media != nil &&
			part.Media.Modality == model.MediaModalityImage && (part.Media.Source.Kind == model.MediaSourceAttachment ||
			(part.Media.Source.Kind == model.MediaSourceInline && strings.TrimSpace(part.Media.Source.Data) != "")) {
			hasImage = true
		}
		if part.Kind == model.PartKindJSON && part.JSON != nil {
			hasJSON = true
		}
	}
	showParts := results[0].Name == "js_exec" || hasImage || len(results[0].Content) > 1 && hasJSON
	if fact != nil && desktopWorldTitle(fact) != "" {
		switch fact.Name {
		case "dtw__exec", "desktop_world__exec":
			showParts = true
		case "dtw__apps", "desktop_world__apps":
			if fact.Result != nil {
				// Mixed inventory is in its own text block, not rawOutput.
				_, structured := fact.Result.Structured()
				showParts = showParts || !structured
			}
		}
	}
	if fact != nil && fact.Result != nil && fact.ResultIncludesReceipt {
		result := fact.Result
		// A receipt-only result keeps the status fallback. Use the complete
		// result for the body count and the checked model parts for display.
		receiptBlocks := 1
		if _, hasData := result.Structured(); hasData {
			receiptBlocks++
		}
		showParts = len(result.Content) > receiptBlocks && (hasImage || len(results[0].Content) > 1)
	}
	if !showParts {
		return nil
	}
	out := make([]eventstream.ToolCallContent, 0, len(results[0].Content))
	for _, part := range results[0].Content {
		var content any
		switch part.Kind {
		case model.PartKindText:
			if part.Text != nil {
				content = eventstream.TextContent{Type: "text", Text: part.Text.Text}
			}
		case model.PartKindJSON:
			if part.JSON != nil {
				content = eventstream.TextContent{Type: "text", Text: string(part.JSON.Value)}
			}
		case model.PartKindMedia:
			if part.Media != nil && part.Media.Modality == model.MediaModalityImage && part.Media.Source.Kind == model.MediaSourceAttachment {
				content = attachmentContent{Type: attachmentContentType, Ref: part.Media.Source.Attachment, MIME: part.Media.MimeType}
			} else if part.Media != nil && part.Media.Modality == model.MediaModalityImage && part.Media.Source.Kind == model.MediaSourceInline {
				content = map[string]any{
					"type": "image", "mimeType": part.Media.MimeType, "data": part.Media.Source.Data,
				}
			}
		}
		if content != nil {
			out = append(out, eventstream.ToolCallContent{Type: "content", Content: content})
		}
	}
	return out
}
