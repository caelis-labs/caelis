package providers

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/model"
)

// SearchWeb explicitly enables hosted search for this one stateless request.
func (l *chatGPTLLM) SearchWeb(ctx context.Context, req model.WebSearchRequest) (model.WebSearchResponse, error) {
	req = model.NormalizeWebSearchRequest(req)
	if l == nil || req.Query == "" {
		return model.WebSearchResponse{}, fmt.Errorf("chatgpt: web search query is required")
	}
	ctx, cancel := webSearchRequestContext(ctx, l.requestTimeout)
	defer cancel()
	input := &model.Request{Messages: []model.Message{model.NewTextMessage(model.RoleUser, req.Query)}}
	payload, err := l.buildRequest(ctx, input)
	if err != nil {
		return model.WebSearchResponse{}, err
	}
	payload.Tools = []chatGPTTool{{Type: "web_search"}}
	payload.ToolChoice = "required"
	out := model.WebSearchResponse{Query: req.Query, Provider: l.provider, Model: l.name}
	refs := map[string]string{}
	searched := false
	// Item snapshots can appear both in output_item.done and response.completed.
	observe := func(item chatGPTOutputItem) {
		if item.Type == "web_search_call" && (item.Status == "" || item.Status == "completed") {
			searched = true
		}
		for _, part := range item.Content {
			for _, a := range part.Annotations {
				u := strings.TrimSpace(a.URL)
				if a.Type != "url_citation" || u == "" || refs[u] != "" {
					continue
				}
				refs[u] = fmt.Sprintf("citation-%d", len(out.Results))
				out.Results = append(out.Results, model.WebSearchResult{URL: u, Title: a.Title, RefID: refs[u], Source: chatGPTSearchHostname(u)})
			}
		}
	}
	l.stream(ctx, input, payload, observe, func(event *model.StreamEvent, e error) bool {
		if e != nil {
			err = e
			return false
		}
		if event.Response != nil {
			r := event.Response
			out.Answer, out.Citations = trimCitedText(r.Message.TextContent(), r.Message.TextContentCitations())
			out.Usage = r.Usage
			out.Model = r.Model
		}
		return true
	})
	if err != nil {
		return model.WebSearchResponse{}, err
	}
	if !searched || out.Answer == "" && len(out.Results) == 0 {
		return model.WebSearchResponse{}, fmt.Errorf("chatgpt: missing web search output")
	}
	for _, citation := range out.Citations {
		for i, source := range citation.Sources {
			if ref := refs[source.URL]; ref != "" {
				citation.Sources[i].RefID = ref
			}
		}
	}
	return out, nil
}

func chatGPTSearchHostname(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www.")
}
