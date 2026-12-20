package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/wire"
)

// HostRefusal is the host refusing a call (409): Text says why and what
// to do, and is shown to the user as-is.
type HostRefusal struct{ Text string }

func (e *HostRefusal) Error() string { return e.Text }

// HostInvalidArgument is the host rejecting what a call asked for (400):
// Text says what is wrong with it, and is shown to the user as-is.
type HostInvalidArgument struct{ Text string }

func (e *HostInvalidArgument) Error() string { return e.Text }

// HostNotFound is the host answering that what a call names does not
// exist (404), in Text.
type HostNotFound struct{ Text string }

func (e *HostNotFound) Error() string { return e.Text }

// postProto POSTs req as protojson to path and decodes the daemon's
// answer into resp, as readProtoResponse does.
func (c *Client) postProto(ctx context.Context, path string, req, resp proto.Message) error {
	r, err := c.sendProto(ctx, path, req)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	return readProtoResponse(r, strings.TrimPrefix(path, "/"), resp)
}

// sendProto POSTs req as protojson to path and returns the daemon's
// answer, whatever its status.
func (c *Client) sendProto(ctx context.Context, path string, req proto.Message) (*http.Response, error) {
	body, err := protojson.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("%s: encode request: %w", strings.TrimPrefix(path, "/"), err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	return c.send(httpReq)
}

// readProtoResponse decodes a relayed host call's 200 answer into resp,
// or returns its failure as hostAnswerError does.
func readProtoResponse(r *http.Response, route string, resp proto.Message) error {
	body, err := readAnswer(r, route)
	if err != nil {
		return err
	}
	if err := protojson.Unmarshal(body, resp); err != nil {
		return fmt.Errorf("%s: decode the answer: %w", route, err)
	}
	return nil
}

// readAnswer is the body of a relayed call's 200 answer, or its failure
// as hostAnswerError types it.
func readAnswer(r *http.Response, route string) ([]byte, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, fmt.Errorf("%s: read the answer: %w", route, err)
	}
	if r.StatusCode != http.StatusOK {
		return nil, hostAnswerError(route, r.StatusCode, body)
	}
	return body, nil
}

// postProtoJSON POSTs req as protojson to path and decodes the daemon's
// 200 answer, JSON the operator writes itself, into resp; a failure is
// returned as hostAnswerError types it.
func (c *Client) postProtoJSON(ctx context.Context, path string, req proto.Message, resp any) error {
	r, err := c.sendProto(ctx, path, req)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	route := strings.TrimPrefix(path, "/")
	body, err := readAnswer(r, route)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, resp); err != nil {
		return fmt.Errorf("%s: decode the answer: %w", route, err)
	}
	return nil
}

// postProtoStream POSTs req as protojson to path and reads the relayed
// host stream: each event, decoded into one newEv makes, goes to
// onEvent until onEvent says it was the last or fails. A stream refused
// or failed before its first event returns that failure as
// hostAnswerError types it; one that ends early after it returns
// *streamEndedError, wrapping the relay's failure typed the same way.
func postProtoStream[Ev wire.RelayEvent](ctx context.Context, c *Client, path string, req proto.Message, newEv func() Ev, onEvent func(Ev) (last bool, err error)) error {
	route := strings.TrimPrefix(path, "/")
	body, err := protojson.Marshal(req)
	if err != nil {
		return fmt.Errorf("%s: encode request: %w", route, err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.send(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := readHostStreamStart(resp, route); err != nil {
		return err
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), wire.MaxEventLine)
	for sc.Scan() {
		ev := newEv()
		if err := protojson.Unmarshal(sc.Bytes(), ev); err != nil {
			return &streamEndedError{fmt.Errorf("%s: decode an event: %w", route, err)}
		}
		if f := ev.GetFailure(); f != nil {
			return &streamEndedError{hostAnswerError(route, int(f.GetHttpStatus()), []byte(f.GetText()))}
		}
		if last, err := onEvent(ev); err != nil || last {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return &streamEndedError{fmt.Errorf("%s: read the events: %w", route, err)}
	}
	return &streamEndedError{fmt.Errorf("%s: the events ended without a result", route)}
}

// streamEndedError is a relayed host stream that began and then ended
// without its last event: what the host was doing may go on.
type streamEndedError struct{ err error }

func (e *streamEndedError) Error() string { return e.err.Error() }

func (e *streamEndedError) Unwrap() error { return e.err }

// postCancel POSTs a cancel of project's running call to path: nil once
// the host has taken it, *HostNotFound when no such call runs.
func (c *Client) postCancel(ctx context.Context, path, project string) error {
	resp, err := c.do(ctx, http.MethodPost, path+"?project="+url.QueryEscape(project))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	route := strings.TrimPrefix(path, "/")
	if err != nil {
		return fmt.Errorf("%s: read the answer: %w", route, err)
	}
	return hostAnswerError(route, resp.StatusCode, body)
}

// readHostStreamStart returns nil when a relayed host stream began (200),
// or its failure as hostAnswerError does.
func readHostStreamStart(r *http.Response, route string) error {
	if r.StatusCode == http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return fmt.Errorf("%s: read the answer: %w", route, err)
	}
	return hostAnswerError(route, r.StatusCode, body)
}

// hostAnswerError is a relayed host call's failure as the daemon
// answered it: a 409 is *HostRefusal, a 400 *HostInvalidArgument and a
// 404 *HostNotFound, each carrying the host's text; any other status is
// an error naming route, the status and the body.
func hostAnswerError(route string, code int, body []byte) error {
	switch code {
	case http.StatusConflict:
		return &HostRefusal{Text: string(body)}
	case http.StatusBadRequest:
		return &HostInvalidArgument{Text: string(body)}
	case http.StatusNotFound:
		return &HostNotFound{Text: string(body)}
	default:
		return fmt.Errorf("%s: status %d: %s", route, code, strings.TrimSpace(string(body)))
	}
}
