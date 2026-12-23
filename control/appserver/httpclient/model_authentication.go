package httpclient

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/wirev1"
	"github.com/caelis-labs/caelis/control/modelconfig"
)

// A lost stream cannot prove whether sign-in completed. Preserve the operation
// identity for reconciliation and never start a second authorization here.
func (c *Client) authenticateModel(ctx context.Context, req appserver.ConnectModelRequest) (appserver.CommandResult, error) {
	headers, err := commandHeaders(req.WriteBase)
	if err != nil {
		return appserver.CommandResult{}, err
	}
	headers.Set("Accept", "text/event-stream")
	unknown := appserver.CommandResult{OperationID: req.OperationID, Outcome: appserver.OutcomeUnknown}
	resp, err := c.do(ctx, http.MethodPost, "/configuration/connect-model", nil, req, headers)
	if err != nil {
		return unknown, err
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64<<10), c.maxEventBytes)
	var sequence uint64
	for {
		frame, err := readRemoteSSEFrame(scanner)
		if err != nil {
			return unknown, fmt.Errorf("control http client: authentication stream ended without a receipt: %w", err)
		}
		var snapshot appserver.ModelAuthenticationSnapshot
		if frame.event != "model_authentication" || wirev1.Unmarshal(frame.data, &snapshot) != nil ||
			snapshot.OperationID != req.OperationID || snapshot.Sequence == 0 || snapshot.Sequence < sequence {
			return unknown, errors.New("control http client: invalid authentication snapshot")
		}
		if snapshot.Sequence == sequence {
			continue // A coalesced progress notification can repeat a snapshot.
		}
		sequence = snapshot.Sequence
		if snapshot.Phase == "finished" {
			if snapshot.Result == nil || snapshot.Result.OperationID != req.OperationID || !snapshot.Result.Outcome.Valid() {
				return unknown, errors.New("control http client: invalid authentication receipt")
			}
			return commandOutcome(*snapshot.Result)
		}
		modelconfig.ReportAuthProgress(ctx, modelconfig.AuthProgress{
			Provider: req.Config.Provider, Phase: modelconfig.AuthProgressPhase(snapshot.Phase),
			VerificationURL: snapshot.VerificationURL, UserCode: snapshot.UserCode,
		})
	}
}
