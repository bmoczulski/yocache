package main

// Hash-equivalence server, spoken over WebSocket.
//
// bitbake's hash-equivalence service (which lets independent builders agree that
// two different task input hashes produce the same output, so sstate is reused
// across machines) talks a bespoke line-delimited JSON protocol — "OEHASHEQUIV"
// over bb.asyncrpc. That protocol is also offered natively over ws://, and
// BB_HASHSERVE accepts a ws/wss address directly, so yocache can BE the
// authoritative hash-equiv server over an HTTP-friendly transport (no custom TCP
// port between machines, TLS via wss, shares port 6768). Point a build at it with
//
//     BB_HASHSERVE = "ws://yocache.local:6768/hashequiv"
//
// (in local.conf/site.conf — cooker reads BB_HASHSERVE, a per-recipe class can't
// set it).
//
// Over WebSocket each message is already framed, so none of the newline-framing
// or 32 KiB chunking in bb.asyncrpc's StreamConnection applies — one frame is one
// message. We mirror the subset of the protocol a build actually exercises
// (verified against bitbake's siggen + hashserv.server): the handshake, ping,
// get/get-outhash/report/report-equiv, and the get-stream/exists-stream
// pipelined modes. On top of that, get-stats answers bitbake-hashclient and
// pre-build health checks; a build never sends it.
//
// Not implemented, so answered with "Unrecognized command":
//   - auth and the user RPCs. A build does send auth when BB_HASHSERVE_USERNAME
//     and BB_HASHSERVE_PASSWORD (or ~/.netrc) are set, so authenticated setups
//     can't use this server yet.
//   - get-db-usage and get-db-query-columns (read-only, bitbake-hashclient only).
//   - the admin RPCs: reset-stats, backfill-wait, remove, gc-*, clean-unused.
//
// This is backed by a SQLite store (hashequiv_store.go): first-write-wins
// unihashes per (method, taskhash), plus cross-output equivalence — a reported
// outhash that matches an earlier taskhash's outhash unifies onto that earlier
// taskhash's unihash, mirroring bitbake's own hashserv
// (get_equivalent_for_outhash). That covers both identical taskhashes across
// machines and different taskhashes whose task output happens to match, and
// survives a restart.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const hashEquivProto = "OEHASHEQUIV"

// outhashRecord is one report in the outhashes_v2 table: an output hash and the
// taskhash that produced it, plus the optional provenance bitbake sends along
// (owner always when set; PN/PV/PR/task/outhash_siginfo only with
// SSTATE_HASHEQUIV_REPORT_TASKDATA = "1"). Empty means not sent (NULL in the
// table). Created and Unihash are only filled in on reads: Created is set by
// the store, and Unihash comes from the taskhash's unihashes row — the table
// doesn't store one.
type outhashRecord struct {
	Method         string
	Taskhash       string
	Outhash        string
	Created        string
	Owner          string
	PN             string
	PV             string
	PR             string
	Task           string
	OuthashSiginfo string
	Unihash        string
}

// reportFields returns the optional columns of rec as get-outhash sends them:
// JSON null for anything not on record, as bitbake's server does.
func (rec outhashRecord) reportFields() map[string]any {
	nullable := func(v string) any {
		if v == "" {
			return nil
		}
		return v
	}
	return map[string]any{
		"created":         nullable(rec.Created),
		"owner":           nullable(rec.Owner),
		"PN":              nullable(rec.PN),
		"PV":              nullable(rec.PV),
		"PR":              nullable(rec.PR),
		"task":            nullable(rec.Task),
		"outhash_siginfo": nullable(rec.OuthashSiginfo),
	}
}

// hashEquiv is the WebSocket handler that serves the OEHASHEQUIV protocol over
// the SQLite-backed store (hashequiv_store.go).
type hashEquiv struct {
	store    *hashEquivStore
	log      *slog.Logger
	ledger   *Ledger
	stats    *hashEquivRequestStats // shared by every view of one store
	metrics  *metrics               // optional; nil records nothing
	commands map[string]heqCommand
	// dropOn names commands answered by closing the connection, unanswered;
	// see readOnly.
	dropOn map[string]bool
}

// sample records one request's handling time, both for bitbake's get-stats
// (h.stats) and, per command, for /metrics.
func (h *hashEquiv) sample(command string, elapsed time.Duration) {
	h.stats.add(elapsed.Seconds())
	h.metrics.observeHashEquiv(command, elapsed.Seconds())
}

func newHashEquiv(store *hashEquivStore, log *slog.Logger, ledger *Ledger) *hashEquiv {
	h := &hashEquiv{store: store, log: log, ledger: ledger, stats: &hashEquivRequestStats{}}
	h.commands = h.commandTable()
	return h
}

// errDroppedCommand ends a connection whose client sent a command listed in
// hashEquiv.dropOn.
var errDroppedCommand = errors.New("hashequiv: command refused on a read-only listener")

// readOnly returns a view of h, sharing its store, stats and metrics, that
// answers the way bitbake's own hashserv does when started read-only
// (hashserv/server.py, ServerClient): reads are unchanged, report stores
// nothing and answers like report_readonly, and report-equiv is not a known
// command there, so the server drops the connection without a reply. The
// client then retries and gives up with a ConnectionError, which siggen
// downgrades to a warning; an invoke-error reply instead would raise an
// InvokeError that siggen does not catch, failing the task.
func (h *hashEquiv) readOnly() *hashEquiv {
	ro := *h
	ro.commands = h.commandTable()
	ro.commands["report"] = ro.handleReportReadOnly
	delete(ro.commands, "report-equiv")
	ro.dropOn = map[string]bool{"report-equiv": true}
	return &ro
}

// heqTransport is the send/recv contract serve/dispatch/handle* need from a
// connection, satisfied by both heConn (WebSocket) and heTCPConn (raw TCP,
// hashequiv_tcp.go).
type heqTransport interface {
	recv() (string, error)
	send(msg string) error
	recvMessage() (map[string]json.RawMessage, error)
	sendMessage(v any) error
}

// heConn wraps a WebSocket with the send/recv helpers that mirror bb.asyncrpc's
// StreamConnection: recv/send move one raw frame (a "line"), recvMessage/
// sendMessage move one JSON frame. Over WebSocket framing is intrinsic, so there
// is no newline or chunk handling.
type heConn struct {
	ws  *websocket.Conn
	ctx context.Context
}

func (c *heConn) recv() (string, error) {
	_, data, err := c.ws.Read(c.ctx)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (c *heConn) send(msg string) error {
	return c.ws.Write(c.ctx, websocket.MessageText, []byte(msg))
}

func (c *heConn) recvMessage() (map[string]json.RawMessage, error) {
	line, err := c.recv()
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		return nil, fmt.Errorf("bad message %q: %w", line, err)
	}
	return m, nil
}

func (c *heConn) sendMessage(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.send(string(b))
}

func (h *hashEquiv) handle(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// Internal build-farm service; the Origin check is browser-CSRF
		// protection and bitbake's client is not a browser.
		InsecureSkipVerify: true,
	})
	if err != nil {
		h.log.Warn("hashequiv: accept failed", "err", err, "remote", r.RemoteAddr)
		return
	}
	// report payloads can carry outhash_siginfo (large) when
	// SSTATE_HASHEQUIV_REPORT_TASKDATA=1; don't truncate them.
	ws.SetReadLimit(32 << 20)
	defer ws.CloseNow()

	conn := &heConn{ws: ws, ctx: r.Context()}
	switch err := h.serve(conn, r.RemoteAddr); {
	case err == nil:
	case errors.Is(err, io.EOF),
		errors.Is(err, context.Canceled),
		websocket.CloseStatus(err) == websocket.StatusNormalClosure,
		websocket.CloseStatus(err) == websocket.StatusGoingAway,
		websocket.CloseStatus(err) == websocket.StatusAbnormalClosure:
		h.log.Debug("hashequiv: client disconnected", "remote", r.RemoteAddr)
	case errors.Is(err, errDroppedCommand): // already logged by dispatch
	default:
		h.log.Warn("hashequiv: client error", "err", err, "remote", r.RemoteAddr)
	}
}

// serve runs the per-connection handshake then the message loop. It returns the
// first transport error (including a normal close), which handle() classifies.
func (h *hashEquiv) serve(c heqTransport, remote string) error {
	// Handshake line: "OEHASHEQUIV <version>".
	hello, err := c.recv()
	if err != nil {
		return err
	}
	parts := strings.Fields(hello)
	if len(parts) != 2 || parts[0] != hashEquivProto {
		return fmt.Errorf("bad protocol header %q", hello)
	}
	if !validProtoVersion(parts[1]) {
		return fmt.Errorf("unsupported protocol version %q", parts[1])
	}

	// Headers until an empty frame. bitbake sends "needs-headers: false" by
	// default; we expose no server headers, so we only have to terminate the
	// (empty) reply block if the client asked for one.
	needsHeaders := false
	for {
		hdr, err := c.recv()
		if err != nil {
			return err
		}
		if hdr == "" {
			break
		}
		if tag, val, ok := strings.Cut(hdr, ":"); ok &&
			strings.EqualFold(strings.TrimSpace(tag), "needs-headers") {
			needsHeaders = strings.TrimSpace(val) == "true"
		}
	}
	if needsHeaders {
		if err := c.send(""); err != nil {
			return err
		}
	}

	h.log.Info("hashequiv: client connected", "remote", remote, "version", parts[1])

	for {
		msg, err := c.recvMessage()
		if err != nil {
			return err
		}
		if err := h.dispatch(c, msg); err != nil {
			return err
		}
	}
}

// dispatch handles one message. Each message is an object with a single command
// key, mirroring bb.asyncrpc's dispatch_message.
func (h *hashEquiv) dispatch(c heqTransport, msg map[string]json.RawMessage) error {
	if _, ok := msg["get-stream"]; ok {
		return h.handleStream(c, "get-stream", h.lookupStream)
	}
	if _, ok := msg["exists-stream"]; ok {
		return h.handleStream(c, "exists-stream", h.existsStream)
	}
	for cmd, raw := range msg {
		handler, ok := h.commands[cmd]
		if !ok {
			continue
		}
		// Every recognized command is a request sample, as in bitbake's
		// dispatch_message; streams are sampled per line in handleStream.
		// The clock stops before the reply is sent: bitbake times only the
		// handler, and asyncrpc writes the response after dispatch returns.
		started := time.Now()
		reply := handler(raw)
		h.sample(cmd, time.Since(started))
		return c.sendMessage(reply)
	}

	var cmd string
	for k := range msg {
		cmd = k
		break
	}
	if h.dropOn[cmd] {
		h.log.Warn("hashequiv: refused on read-only listener, dropping connection", "cmd", cmd)
		return errDroppedCommand
	}
	h.log.Warn("hashequiv: unrecognized command", "cmd", cmd)
	return c.sendMessage(invokeErr(fmt.Errorf("Unrecognized command %q", cmd)))
}

// heqCommand handles one non-stream command and returns the reply to send.
type heqCommand func(raw json.RawMessage) any

// commandTable maps each non-stream command to its handler. dispatch both
// routes and times through it, so a command added here is counted by
// get-stats without a second list to keep in sync.
func (h *hashEquiv) commandTable() map[string]heqCommand {
	return map[string]heqCommand{
		"get":          h.handleGet,
		"get-outhash":  h.handleGetOuthash,
		"report":       h.handleReport,
		"report-equiv": h.handleReportEquiv,
		"ping":         h.handlePing,
		"get-stats":    h.handleGetStats,
	}
}

func (h *hashEquiv) handlePing(json.RawMessage) any {
	return map[string]any{"alive": true}
}

func (h *hashEquiv) handleGetStats(json.RawMessage) any {
	return map[string]any{"requests": h.stats.snapshot()}
}

// handleStream mirrors bb.asyncrpc._stream_handler: ack with a JSON-quoted "ok"
// (the client reads it as a message), then for each raw line send fn(line) as a
// raw frame, until "END" (or an empty line / close), then a raw "ok" ack.
func (h *hashEquiv) handleStream(c heqTransport, command string, fn func(string) string) error {
	if err := c.sendMessage("ok"); err != nil {
		return err
	}
	for {
		line, err := c.recv()
		if err != nil {
			return err
		}
		if line == "" {
			break
		}
		started := time.Now()
		if line == "END" {
			h.sample(command, time.Since(started))
			break
		}
		err = c.send(fn(line))
		h.sample(command, time.Since(started))
		if err != nil {
			return err
		}
	}
	return c.send("ok")
}

// lookupStream backs get-stream: "<method> <taskhash>" -> unihash, or "" on miss
// (which bitbake reads as "no equivalence, use the taskhash"). A store error is
// logged and degraded to a miss — a flaky DB costs a cache hit, it doesn't stall
// the build.
func (h *hashEquiv) lookupStream(line string) string {
	f := strings.Fields(line)
	if len(f) != 2 {
		return ""
	}
	u, ok, err := h.store.getEquivalent(f[0], f[1])
	if err != nil {
		h.log.Warn("hashequiv: get-stream lookup failed", "err", err, "method", f[0])
		return ""
	}
	if !ok {
		return ""
	}
	return u
}

// existsStream backs exists-stream: a unihash -> "true"/"false". A store error is
// logged and degraded to "false" (treated as absent) for the same reason.
func (h *hashEquiv) existsStream(line string) string {
	ok, err := h.store.unihashExists(line)
	if err != nil {
		h.log.Warn("hashequiv: exists-stream lookup failed", "err", err)
		return "false"
	}
	if ok {
		return "true"
	}
	return "false"
}

func (h *hashEquiv) handleGet(raw json.RawMessage) any {
	var req struct {
		Taskhash string `json:"taskhash"`
		Method   string `json:"method"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return invokeErr(err)
	}
	u, ok, err := h.store.getEquivalent(req.Method, req.Taskhash)
	if err != nil {
		h.log.Warn("hashequiv: get lookup failed", "err", err, "method", req.Method)
		return nil // degrade to a miss; the build recomputes
	}
	if !ok {
		return nil // JSON null — bitbake's "no result"
	}
	return map[string]any{
		"method":   req.Method,
		"taskhash": req.Taskhash,
		"unihash":  u,
	}
}

func (h *hashEquiv) handleGetOuthash(raw json.RawMessage) any {
	var req struct {
		Method      string `json:"method"`
		Outhash     string `json:"outhash"`
		Taskhash    string `json:"taskhash"`
		WithUnihash *bool  `json:"with_unihash"` // bitbake defaults it to true
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return invokeErr(err)
	}
	withUnihash := req.WithUnihash == nil || *req.WithUnihash
	rec, ok, err := h.store.getOuthash(req.Method, req.Outhash, withUnihash)
	if err != nil {
		h.log.Warn("hashequiv: get-outhash lookup failed", "err", err, "method", req.Method)
		return nil
	}
	if !ok {
		return nil
	}
	resp := rec.reportFields()
	resp["method"] = rec.Method
	resp["outhash"] = rec.Outhash
	resp["taskhash"] = rec.Taskhash
	if withUnihash {
		resp["unihash"] = rec.Unihash
	}
	return resp
}

func (h *hashEquiv) handleReport(raw json.RawMessage) any {
	var req struct {
		Method         string `json:"method"`
		Taskhash       string `json:"taskhash"`
		Outhash        string `json:"outhash"`
		Unihash        string `json:"unihash"`
		Owner          string `json:"owner"`
		PN             string `json:"PN"`
		PV             string `json:"PV"`
		PR             string `json:"PR"`
		Task           string `json:"task"`
		OuthashSiginfo string `json:"outhash_siginfo"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return invokeErr(err)
	}
	inserted, err := h.store.insertOuthash(outhashRecord{
		Method:         req.Method,
		Taskhash:       req.Taskhash,
		Outhash:        req.Outhash,
		Owner:          req.Owner,
		PN:             req.PN,
		PV:             req.PV,
		PR:             req.PR,
		Task:           req.Task,
		OuthashSiginfo: req.OuthashSiginfo,
	})
	if err != nil {
		// Still look for an equivalent: the earlier reports are intact.
		h.log.Warn("hashequiv: outhash persist failed", "err", err, "method", req.Method)
		inserted = true
	}

	// Cross-output equivalence, as bitbake's hashserv does it: only a report
	// we haven't seen before looks for an earlier taskhash with the same
	// output, and adopts the unihash of the oldest one (that still has its
	// archive, with requireSstate). A repeat of a known report keeps whatever
	// its taskhash already has.
	reportUnihash := req.Unihash
	if inserted {
		if u, ok, err := h.store.equivalentForOuthash(req.Method, req.Outhash, req.Taskhash); err != nil {
			h.log.Warn("hashequiv: outhash lookup failed", "err", err, "method", req.Method)
		} else if ok {
			reportUnihash = u
		}
	}

	// On a write failure, fall back to the reported unihash so the build
	// still gets an answer (it just won't be shared with other machines).
	unihash, err := h.store.insertUnihash(req.Method, req.Taskhash, reportUnihash)
	if err != nil {
		h.log.Warn("hashequiv: unihash persist failed", "err", err, "method", req.Method)
		unihash = reportUnihash
	}
	h.log.Info("hashequiv report",
		"method", req.Method,
		"taskhash", short(req.Taskhash),
		"unihash", short(unihash))
	h.ledger.RecordHashEquivSet(req.Method, req.Taskhash, unihash, "")
	return map[string]any{
		"taskhash": req.Taskhash,
		"method":   req.Method,
		"unihash":  unihash,
	}
}

// handleReportReadOnly mirrors bitbake's report_readonly: answer with the
// unihash of the oldest report of the same output, if it is still backed by a
// stored archive, else with the client's own unihash, and store nothing.
func (h *hashEquiv) handleReportReadOnly(raw json.RawMessage) any {
	var req struct {
		Method   string `json:"method"`
		Taskhash string `json:"taskhash"`
		Outhash  string `json:"outhash"`
		Unihash  string `json:"unihash"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return invokeErr(err)
	}
	unihash := req.Unihash
	rec, ok, err := h.store.getOuthash(req.Method, req.Outhash, true)
	switch {
	case err != nil:
		h.log.Warn("hashequiv: outhash lookup failed", "err", err, "method", req.Method)
	case ok:
		unihash = rec.Unihash
	}
	h.log.Debug("hashequiv report (read-only)",
		"method", req.Method,
		"taskhash", short(req.Taskhash),
		"unihash", short(unihash))
	return map[string]any{
		"taskhash": req.Taskhash,
		"method":   req.Method,
		"unihash":  unihash,
	}
}

func (h *hashEquiv) handleReportEquiv(raw json.RawMessage) any {
	var req struct {
		Method   string `json:"method"`
		Taskhash string `json:"taskhash"`
		Unihash  string `json:"unihash"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return invokeErr(err)
	}
	unihash, err := h.store.insertUnihash(req.Method, req.Taskhash, req.Unihash)
	if err != nil {
		h.log.Warn("hashequiv: unihash persist failed", "err", err, "method", req.Method)
		unihash = req.Unihash
	}
	h.ledger.RecordHashEquivSet(req.Method, req.Taskhash, unihash, "")
	return map[string]any{
		"taskhash": req.Taskhash,
		"method":   req.Method,
		"unihash":  unihash,
	}
}

// validProtoVersion mirrors hashserv ServerClient.validate_proto_version:
// accept (1,0) < ver <= (1,1). Today only "1.1" qualifies.
func validProtoVersion(v string) bool {
	var maj, min int
	if _, err := fmt.Sscanf(v, "%d.%d", &maj, &min); err != nil {
		return false
	}
	gtLow := maj > 1 || (maj == 1 && min > 0)
	leHigh := maj < 1 || (maj == 1 && min <= 1)
	return gtLow && leHigh
}

// invokeErr builds the {"invoke-error": {"message": ...}} reply bitbake's client
// recognises and raises (see bb.asyncrpc check_invoke_error).
func invokeErr(err error) map[string]any {
	return map[string]any{"invoke-error": map[string]any{"message": err.Error()}}
}

// short trims a 64-hex hash for readable logs.
func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
