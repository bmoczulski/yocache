package main

import (
	"encoding/json"
	"testing"
)

// heqCall sends one command and returns its reply.
func heqCall(t *testing.T, c heqTransport, cmd string, args map[string]any) map[string]json.RawMessage {
	t.Helper()
	if err := c.sendMessage(map[string]any{cmd: args}); err != nil {
		t.Fatalf("sendMessage(%s): %v", cmd, err)
	}
	resp, err := c.recvMessage()
	if err != nil {
		t.Fatalf("recvMessage(%s): %v", cmd, err)
	}
	return resp
}

// TestReadOnlyReport checks report on a read-only view answers like bitbake's
// report_readonly and stores nothing.
func TestReadOnlyReport(t *testing.T) {
	h := newTestHashEquiv(t)
	rw := dialHeqTCP(t, startTestHeqTCPServer(t, h))
	ro := dialHeqTCP(t, startTestHeqTCPServer(t, h.readOnly()))

	// Unknown output: the client's own unihash comes back.
	resp := heqCall(t, ro, "report", map[string]any{
		"method": "m", "taskhash": "t0", "outhash": "o0", "unihash": "u0",
	})
	if got := rawJSONString(t, resp, "unihash"); got != "u0" {
		t.Errorf("unknown output: unihash = %q, want u0", got)
	}
	if n := countOuthashRows(t, h.store, "o0"); n != 0 {
		t.Errorf("read-only report stored %d outhash rows, want 0", n)
	}

	// Known output: the earlier report's unihash comes back.
	heqCall(t, rw, "report", map[string]any{
		"method": "m", "taskhash": "t1", "outhash": "o1", "unihash": "u1",
	})
	resp = heqCall(t, ro, "report", map[string]any{
		"method": "m", "taskhash": "t2", "outhash": "o1", "unihash": "u2",
	})
	if got := rawJSONString(t, resp, "unihash"); got != "u1" {
		t.Errorf("known output: unihash = %q, want u1", got)
	}
	if n := countOuthashRows(t, h.store, "o1"); n != 1 {
		t.Errorf("outhash rows after read-only report = %d, want 1", n)
	}
	for _, task := range []string{"t0", "t2"} {
		if _, ok, err := h.store.getEquivalent("m", task); err != nil || ok {
			t.Errorf("getEquivalent(%s) = ok %v, err %v; want nothing stored", task, ok, err)
		}
	}

	// Reads are unchanged on the read-only view.
	resp = heqCall(t, ro, "get", map[string]any{"method": "m", "taskhash": "t1"})
	if got := rawJSONString(t, resp, "unihash"); got != "u1" {
		t.Errorf("get on read-only view: unihash = %q, want u1", got)
	}
}

// TestReadOnlyReportEquivDropsConnection checks report-equiv on a read-only
// view closes the connection without a reply and stores nothing, as bitbake's
// read-only hashserv does.
func TestReadOnlyReportEquivDropsConnection(t *testing.T) {
	h := newTestHashEquiv(t)
	ro := dialHeqTCP(t, startTestHeqTCPServer(t, h.readOnly()))

	if err := ro.sendMessage(map[string]any{"report-equiv": map[string]any{
		"method": "m", "taskhash": "t1", "unihash": "u1",
	}}); err != nil {
		t.Fatalf("sendMessage(report-equiv): %v", err)
	}
	if resp, err := ro.recvMessage(); err == nil {
		t.Fatalf("report-equiv got reply %v, want the connection closed", resp)
	}
	if _, ok, err := h.store.getEquivalent("m", "t1"); err != nil || ok {
		t.Errorf("getEquivalent(t1) = ok %v, err %v; want nothing stored", ok, err)
	}
}

// TestReadOnlyUnknownCommandKeepsConnection checks only the listed commands
// drop the connection: an unknown one still gets an invoke-error reply.
func TestReadOnlyUnknownCommandKeepsConnection(t *testing.T) {
	h := newTestHashEquiv(t)
	ro := dialHeqTCP(t, startTestHeqTCPServer(t, h.readOnly()))

	resp := heqCall(t, ro, "no-such-command", nil)
	if _, ok := resp["invoke-error"]; !ok {
		t.Fatalf("unknown command reply = %v, want invoke-error", resp)
	}
	resp = heqCall(t, ro, "ping", nil)
	if got := string(resp["alive"]); got != "true" {
		t.Errorf("ping after unknown command: alive = %s, want true", got)
	}
}

// TestReadOnlyLeavesReadWriteUnchanged checks taking a read-only view does
// not change the commands of the view it was taken from.
func TestReadOnlyLeavesReadWriteUnchanged(t *testing.T) {
	h := newTestHashEquiv(t)
	_ = h.readOnly()
	rw := dialHeqTCP(t, startTestHeqTCPServer(t, h))

	resp := heqCall(t, rw, "report-equiv", map[string]any{
		"method": "m", "taskhash": "t1", "unihash": "u1",
	})
	if got := rawJSONString(t, resp, "unihash"); got != "u1" {
		t.Errorf("report-equiv on read-write view: unihash = %q, want u1", got)
	}
}
