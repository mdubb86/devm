package operator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/wire"
)

// relayContext is r's context, also ended when the daemon stops: a
// held-open relay would keep the daemon's shutdown waiting.
func (s *Server) relayContext(r *http.Request) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(r.Context())
	go func() {
		select {
		case <-s.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// hostOpContext is the context of a host call about project the
// operator must see to its end whether or not the CLI stays: it ends
// only when the daemon stops.
func (s *Server) hostOpContext(project string) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(daemonlog.WithProject(context.Background(), project))
	go func() {
		select {
		case <-s.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// decodeProtoBody reads r's protojson body into msg. On failure it
// answers 400 and returns false.
func decodeProtoBody(w http.ResponseWriter, r *http.Request, route string, msg proto.Message) bool {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, route+": read body: "+err.Error(), http.StatusBadRequest)
		return false
	}
	if err := protojson.Unmarshal(body, msg); err != nil {
		http.Error(w, route+": decode body: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

// writeText answers code with exactly text as the body, which the CLI
// shows as-is.
func writeText(w http.ResponseWriter, code int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(text))
}

// writeHostError answers a host call's failure by its gRPC status: a
// refusal (FailedPrecondition) is 409, InvalidArgument 400 and NotFound
// 404, each with the host's text as the body; anything else is a
// failure, logged and answered 500.
func writeHostError(ctx context.Context, w http.ResponseWriter, route, project string, err error) {
	code, ok := hostErrorStatus(ctx, route, project, err)
	if !ok {
		failRequest(ctx, w, http.StatusInternalServerError, route, project, err.Error())
		return
	}
	writeText(w, code, status.Convert(err).Message())
}

// hostErrorStatus is the HTTP status of a host call's failure the user
// acts on: 409 for a refusal (FailedPrecondition, logged as one), 400
// for InvalidArgument and 404 for NotFound. ok is false for any other
// failure, which the caller handles as the daemon's own.
func hostErrorStatus(ctx context.Context, route, project string, err error) (code int, ok bool) {
	switch status.Code(err) {
	case codes.FailedPrecondition:
		daemonlog.Infof(ctx, "%s: %s: refused: %s", route, project, status.Convert(err).Message())
		return http.StatusConflict, true
	case codes.InvalidArgument:
		return http.StatusBadRequest, true
	case codes.NotFound:
		return http.StatusNotFound, true
	default:
		return 0, false
	}
}

// requestProject is the project a host request names, for the log, or
// "" when it names none.
func requestProject(req proto.Message) string {
	if p, ok := req.(interface{ GetProject() string }); ok {
		return p.GetProject()
	}
	return ""
}

// relayUnary serves a POST whose protojson body is a host request: it
// calls the host with it and answers the host's response as protojson,
// or its failure as writeHostError does.
func relayUnary[Req, Resp proto.Message](w http.ResponseWriter, r *http.Request, route string, newReq func() Req, call func(context.Context, Req) (Resp, error)) {
	relayUnaryAs(w, r, route, newReq, call, protoAnswer[Req, Resp])
}

// relayUnaryAs is relayUnary answering the host's response with the
// body answer makes of it.
func relayUnaryAs[Req, Resp proto.Message](w http.ResponseWriter, r *http.Request, route string, newReq func() Req, call func(context.Context, Req) (Resp, error), answer func(Req, Resp) ([]byte, error)) {
	if r.Method != http.MethodPost {
		http.Error(w, route+": POST only", http.StatusMethodNotAllowed)
		return
	}
	req := newReq()
	if !decodeProtoBody(w, r, route, req) {
		return
	}
	answerUnaryAs(w, r.Context(), route, req, call, answer)
}

// answerUnary calls the host with req and answers its response as
// protojson, or its failure as writeHostError does. A call ended by the
// CLI going away is the expected case it is: noted, with no answer.
func answerUnary[Req, Resp proto.Message](w http.ResponseWriter, ctx context.Context, route string, req Req, call func(context.Context, Req) (Resp, error)) {
	answerUnaryAs(w, ctx, route, req, call, protoAnswer[Req, Resp])
}

// protoAnswer is the host's response as protojson.
func protoAnswer[Req, Resp proto.Message](_ Req, resp Resp) ([]byte, error) {
	body, err := protojson.Marshal(resp)
	if err != nil {
		return nil, fmt.Errorf("encode the host's answer: %w", err)
	}
	return body, nil
}

// answerUnaryAs is answerUnary answering the host's response with the
// body answer makes of it. answer failing is the daemon's own failure,
// answered 500 with its text. The project req names is bound to the
// context call and the log see.
func answerUnaryAs[Req, Resp proto.Message](w http.ResponseWriter, ctx context.Context, route string, req Req, call func(context.Context, Req) (Resp, error), answer func(Req, Resp) ([]byte, error)) {
	ctx = daemonlog.WithProject(ctx, requestProject(req))
	resp, err := call(ctx, req)
	if err != nil && ctx.Err() != nil {
		daemonlog.Infof(ctx, "%s: %s: the CLI went away (%v)", route, requestProject(req), err)
		return
	}
	if err != nil {
		writeHostError(ctx, w, route, requestProject(req), err)
		return
	}
	body, err := answer(req, resp)
	if err != nil {
		failRequest(ctx, w, http.StatusInternalServerError, route, requestProject(req), err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// relayStream relays a host stream to the CLI, one protojson event per
// line, until the event isLast accepts. The host refuses or fails a
// stream on its first receive, so the status line waits for it and
// carries such a failure as writeHostError does. A stream that fails
// after its first event ends with one more event, failed's, carrying
// the status writeHostError would have answered and the reason's text
// exactly. The relay ends when the CLI goes away or done closes (the
// daemon stops); recv must end then too. What the host is doing goes on
// either way.
func relayStream[Ev wire.RelayEvent](w http.ResponseWriter, r *http.Request, route, project string, recv func() (Ev, error), isLast func(Ev) bool, failed func(*hostv1.RelayFailure) Ev, done <-chan struct{}) {
	relayEnded := func() bool {
		if r.Context().Err() != nil {
			return true
		}
		select {
		case <-done:
			return true
		default:
			return false
		}
	}

	ev, err := recv()
	if err != nil {
		switch {
		case relayEnded():
			daemonlog.Infof(r.Context(), "%s: %s: the relay ended before the first event (%v); the host goes on", route, project, err)
		case errors.Is(err, io.EOF):
			failRequest(r.Context(), w, http.StatusInternalServerError, route, project, "the host ended the stream without an event")
		default:
			writeHostError(r.Context(), w, route, project, err)
		}
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	// send writes ev to the CLI, reporting whether the relay goes on. An
	// event that cannot be encoded ends the relay with a failure saying
	// so in its place.
	var send func(ev Ev) bool
	send = func(ev Ev) bool {
		line, err := protojson.Marshal(ev)
		if err != nil {
			daemonlog.Errorf(r.Context(), "%s: %s: encode an event for the CLI: %v", route, project, err)
			if ev.GetFailure() == nil {
				send(failed(&hostv1.RelayFailure{HttpStatus: http.StatusInternalServerError, Text: "the daemon could not encode an event: " + err.Error()}))
			}
			return false
		}
		if _, err := w.Write(append(line, '\n')); err != nil {
			daemonlog.Infof(r.Context(), "%s: %s: the relay to the CLI ended (%v); the host goes on", route, project, err)
			return false
		}
		if err := rc.Flush(); err != nil {
			daemonlog.Infof(r.Context(), "%s: %s: the relay to the CLI ended (%v); the host goes on", route, project, err)
			return false
		}
		return true
	}
	for {
		if !send(ev) || isLast(ev) {
			return
		}
		ev, err = recv()
		if err != nil {
			switch {
			case relayEnded():
				daemonlog.Infof(r.Context(), "%s: %s: the relay to the CLI ended (%v); the host goes on", route, project, err)
			case errors.Is(err, io.EOF):
				msg := "the host ended the stream without its last event"
				daemonlog.Errorf(r.Context(), "%s: %s: %s", route, project, msg)
				send(failed(&hostv1.RelayFailure{HttpStatus: http.StatusInternalServerError, Text: msg}))
			default:
				code, ok := hostErrorStatus(r.Context(), route, project, err)
				if !ok {
					daemonlog.Errorf(r.Context(), "%s: %s: receive an event from the host: %v", route, project, err)
					code = http.StatusInternalServerError
				}
				send(failed(&hostv1.RelayFailure{HttpStatus: int32(code), Text: status.Convert(err).Message()}))
			}
			return
		}
	}
}

// relayHostStream serves a POST whose protojson body is a host request
// answered by a stream: call opens the host's stream, and its events
// are relayed (relayStream) until the event isLast accepts. The project
// the request names is bound to the request's context.
func relayHostStream[Req proto.Message, Ev wire.RelayEvent](s *Server, w http.ResponseWriter, r *http.Request, route string, newReq func() Req, call func(context.Context, Req) (recv func() (Ev, error), err error), isLast func(Ev) bool, failed func(*hostv1.RelayFailure) Ev) {
	if r.Method != http.MethodPost {
		http.Error(w, route+": POST only", http.StatusMethodNotAllowed)
		return
	}
	req := newReq()
	if !decodeProtoBody(w, r, route, req) {
		return
	}
	r = r.WithContext(daemonlog.WithProject(r.Context(), requestProject(req)))
	ctx, cancel := s.relayContext(r)
	defer cancel()
	recv, err := call(ctx, req)
	if err != nil {
		failRequest(ctx, w, http.StatusInternalServerError, route, requestProject(req), err.Error())
		return
	}
	relayStream(w, r, route, requestProject(req), recv, isLast, failed, s.done)
}
