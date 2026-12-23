package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"mail/internal/domain"
)

const graphBatchMax = 20

var _ domain.BatchMutator = (*Provider)(nil)

type graphBatchRequest struct {
	Requests []graphBatchSubrequest `json:"requests"`
}

type graphBatchSubrequest struct {
	ID      string            `json:"id"`
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    any               `json:"body,omitempty"`
}

type graphBatchResponse struct {
	Responses []graphBatchSubresponse `json:"responses"`
}

type graphBatchSubresponse struct {
	ID      string            `json:"id"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    json.RawMessage   `json:"body"`
}

// MutateBatch applies one mutation to up to twenty messages per /$batch call.
// Each subresponse is matched to its item by request id: 2xx succeeds and
// non-2xx is classified from its status/headers/body. A failed top-level batch
// or a response missing an item falls back to the single-message Mutate path
// only for those unknown items, never replaying items with a response status.
// PATCH read/flag requests are idempotent and move requests keep their
// immutable message id (Prefer: IdType="ImmutableId") and destination state,
// so one replay of an unknown item is safe.
func (p *Provider) MutateBatch(ctx context.Context, providerIDs []string, m domain.Mutation) ([]error, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(providerIDs) == 0 {
		return nil, nil
	}
	results := make([]error, len(providerIDs))

	var (
		method string
		suffix string
		body   any
		opErr  error
	)
	switch m.Op {
	case "read":
		method, body = http.MethodPatch, patchRequest{IsRead: boolPtr(true)}
	case "unread":
		method, body = http.MethodPatch, patchRequest{IsRead: boolPtr(false)}
	case "flag":
		method, body = http.MethodPatch, patchRequest{Flag: &flagUpdate{FlagStatus: "flagged"}}
	case "unflag":
		method, body = http.MethodPatch, patchRequest{Flag: &flagUpdate{FlagStatus: "notFlagged"}}
	case "archive":
		method, suffix, body = http.MethodPost, "/move", moveRequest{DestinationID: "archive"}
	case "trash":
		method, suffix, body = http.MethodPost, "/move", moveRequest{DestinationID: "deleteditems"}
	case "junk":
		method, suffix, body = http.MethodPost, "/move", moveRequest{DestinationID: "junkemail"}
	case "not_junk":
		method, suffix, body = http.MethodPost, "/move", moveRequest{DestinationID: "inbox"}
	case "move":
		if strings.TrimSpace(m.FolderID) == "" {
			opErr = fmt.Errorf("%w: move requires a destination folder", domain.ErrInvalid)
			break
		}
		dest, err := p.resolveFolderID(ctx, m.FolderID)
		if err != nil {
			opErr = err
			break
		}
		method, suffix, body = http.MethodPost, "/move", moveRequest{DestinationID: dest}
	case "add_label", "remove_label":
		opErr = fmt.Errorf("%w: Microsoft Graph does not support labels", domain.ErrUnsupported)
	default:
		opErr = fmt.Errorf("%w: unsupported graph mutation", domain.ErrInvalid)
	}

	if opErr != nil {
		for i, raw := range providerIDs {
			if strings.TrimSpace(raw) == "" {
				results[i] = fmt.Errorf("%w: graph message id is required", domain.ErrInvalid)
				continue
			}
			results[i] = opErr
		}
		return results, nil
	}

	type batchItem struct {
		idx int
		id  string
	}
	valid := make([]batchItem, 0, len(providerIDs))
	for i, raw := range providerIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			results[i] = fmt.Errorf("%w: graph message id is required", domain.ErrInvalid)
			continue
		}
		valid = append(valid, batchItem{idx: i, id: id})
	}

	// fallback replays one item whose batch outcome is unknown.
	fallback := func(item batchItem) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			results[item.idx] = ctxErr
			return ctxErr
		}
		err := p.Mutate(ctx, item.id, m)
		results[item.idx] = err
		return err
	}

	anySuccess := false
	for start := 0; start < len(valid); start += graphBatchMax {
		end := start + graphBatchMax
		if end > len(valid) {
			end = len(valid)
		}
		chunk := valid[start:end]
		requests := make([]graphBatchSubrequest, len(chunk))
		for i, item := range chunk {
			requests[i] = graphBatchSubrequest{
				ID:      strconv.Itoa(item.idx),
				Method:  method,
				URL:     graphMessagePath(item.id, suffix),
				Headers: map[string]string{"Content-Type": "application/json"},
				Body:    body,
			}
		}
		payload, err := json.Marshal(graphBatchRequest{Requests: requests})
		if err != nil {
			for _, item := range chunk {
				if fallback(item) == nil {
					anySuccess = true
				}
			}
			continue
		}
		_, _, respBody, reqErr := p.do(ctx, http.MethodPost, "/$batch", nil, payload, "application/json", defaultJSONMax)
		if reqErr != nil {
			for _, item := range chunk {
				if fallback(item) == nil {
					anySuccess = true
				}
			}
			continue
		}
		var batchResp graphBatchResponse
		if decodeErr := decodeJSON(respBody, &batchResp); decodeErr != nil {
			for _, item := range chunk {
				if fallback(item) == nil {
					anySuccess = true
				}
			}
			continue
		}
		byID := make(map[string]graphBatchSubresponse, len(batchResp.Responses))
		for _, sub := range batchResp.Responses {
			if sub.ID == "" {
				continue
			}
			if _, exists := byID[sub.ID]; exists {
				continue
			}
			byID[sub.ID] = sub
		}
		for _, item := range chunk {
			sub, ok := byID[strconv.Itoa(item.idx)]
			if !ok || sub.Status == 0 {
				if fallback(item) == nil {
					anySuccess = true
				}
				continue
			}
			if sub.Status >= 200 && sub.Status < 300 {
				anySuccess = true
				continue
			}
			headers := make(http.Header, len(sub.Headers))
			for key, value := range sub.Headers {
				headers.Set(key, value)
			}
			results[item.idx] = parseAPIError(sub.Status, headers, []byte(sub.Body))
		}
	}
	if anySuccess {
		p.invalidateFolderCache()
	}
	return results, nil
}
