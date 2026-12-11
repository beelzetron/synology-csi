/*
Copyright 2021 Synology Inc.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package driver

import (
	"context"
	"errors"
	"io"
	"testing"

	utilexec "k8s.io/utils/exec"
)

type exitCodeErr struct {
	code int
}

func (e exitCodeErr) Error() string   { return "iscsiadm" }
func (e exitCodeErr) ExitStatus() int { return e.code }

type stubCmd struct {
	out []byte
	err error
}

func (c *stubCmd) Run() error                         { _, err := c.CombinedOutput(); return err }
func (c *stubCmd) CombinedOutput() ([]byte, error)    { return c.out, c.err }
func (c *stubCmd) Output() ([]byte, error)            { return c.CombinedOutput() }
func (c *stubCmd) SetDir(string)                      {}
func (c *stubCmd) SetStdin(io.Reader)                 {}
func (c *stubCmd) SetStdout(io.Writer)                {}
func (c *stubCmd) SetStderr(io.Writer)                {}
func (c *stubCmd) SetEnv([]string)                    {}
func (c *stubCmd) StdoutPipe() (io.ReadCloser, error) { return nil, errors.New("not implemented") }
func (c *stubCmd) StderrPipe() (io.ReadCloser, error) { return nil, errors.New("not implemented") }
func (c *stubCmd) Start() error                       { return errors.New("not implemented") }
func (c *stubCmd) Wait() error                        { return errors.New("not implemented") }
func (c *stubCmd) Stop()                              {}

type seqFakeExecutor struct {
	cfg   []stubCmd
	calls [][]string
}

func (s *seqFakeExecutor) Command(cmd string, args ...string) utilexec.Cmd {
	s.calls = append(s.calls, append([]string{cmd}, args...))
	idx := len(s.calls) - 1
	var c stubCmd
	if idx < len(s.cfg) {
		c = s.cfg[idx]
	}
	return &c
}

func (s *seqFakeExecutor) CommandContext(ctx context.Context, cmd string, args ...string) utilexec.Cmd {
	return s.Command(cmd, args...)
}

func TestLoginWithoutSessionCreatesRecordAndLogsIn(t *testing.T) {
	t.Parallel()
	iqn := "iqn.2000-01.com.synology:nas.pvc-login"
	portal := "192.168.1.10:3260"
	ex := &seqFakeExecutor{
		cfg: []stubCmd{
			{out: nil, err: exitCodeErr{code: 21}}, // no active sessions
			{out: nil, err: nil},                   // node record created
			{out: nil, err: nil},                   // login
			{out: nil, err: nil},                   // node.startup=manual
		},
	}
	d := &initiatorDriver{tools: NewTools(ex)}
	if err := d.login(iqn, portal); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"iscsiadm", "-m", "session"},
		{"iscsiadm", "-m", "node", "--targetname", iqn, "--portal", portal, "--op", "new"},
		{"iscsiadm", "-m", "node", "--targetname", iqn, "--portal", portal, "--login"},
		{"iscsiadm", "-m", "node", "--targetname", iqn, "--portal", portal, "--op", "update", "--name", "node.startup", "--value", "manual"},
	}
	if len(ex.calls) != len(want) {
		t.Fatalf("calls: got %d want %d: %#v", len(ex.calls), len(want), ex.calls)
	}
	for i := range want {
		for j := range want[i] {
			if ex.calls[i][j] != want[i][j] {
				t.Fatalf("call %d arg %d: got %q want %q", i, j, ex.calls[i][j], want[i][j])
			}
		}
	}
}

// TestLoginFailsNoDiscovery ensures a failed login does not fall back to
// sendtargets discovery: no discoverydb call may ever appear.
func TestLoginNeverRunsDiscovery(t *testing.T) {
	t.Parallel()
	iqn := "iqn.2000-01.com.synology:nas.pvc-nodisc"
	ex := &seqFakeExecutor{
		cfg: []stubCmd{
			{out: nil, err: exitCodeErr{code: 21}}, // no active sessions
			{out: nil, err: nil},                   // node record created
			{out: nil, err: errors.New("login refused")},
		},
	}
	d := &initiatorDriver{tools: NewTools(ex)}
	if err := d.login(iqn, "192.168.1.10:3260"); err == nil {
		t.Fatal("expected login error")
	}
	for i, call := range ex.calls {
		for _, a := range call {
			if a == "discoverydb" || a == "--discover" {
				t.Fatalf("call %d used discovery: %v", i, call)
			}
		}
	}
}

func TestLogoutWithSessionRunsLogoutThenNodeDelete(t *testing.T) {
	t.Parallel()
	iqn := "iqn.2000-01.com.synology:nas.pvc-test"
	sessionLine := "tcp: [1] 192.168.1.10:3260,1 " + iqn + "\n"
	ex := &seqFakeExecutor{
		cfg: []stubCmd{
			{out: []byte(sessionLine), err: nil},
			{out: nil, err: nil},
			{out: nil, err: nil},
		},
	}
	d := &initiatorDriver{tools: NewTools(ex)}
	if err := d.logout(iqn, "192.168.1.10"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"iscsiadm", "-m", "session"},
		{"iscsiadm", "-m", "node", "--targetname", iqn, "--logout"},
		{"iscsiadm", "-m", "node", "--targetname", iqn, "--op", "delete"},
	}
	if len(ex.calls) != len(want) {
		t.Fatalf("calls: got %d want %d: %#v", len(ex.calls), len(want), ex.calls)
	}
	for i := range want {
		if len(ex.calls[i]) != len(want[i]) {
			t.Fatalf("call %d len: got %v want %v", i, ex.calls[i], want[i])
		}
		for j := range want[i] {
			if ex.calls[i][j] != want[i][j] {
				t.Fatalf("call %d arg %d: got %q want %q", i, j, ex.calls[i][j], want[i][j])
			}
		}
	}
}

// TestLogoutTwiceIdempotent covers NodeUnstageVolume calling logoutTarget after a stage-failure
// rollback already tore down the same IQN (session gone, node records removed).
func TestLogoutTwiceIdempotent(t *testing.T) {
	t.Parallel()
	iqn := "iqn.2000-01.com.synology:nas.pvc-double"
	sessionLine := "tcp: [1] 192.168.1.10:3260,1 " + iqn + "\n"
	ex := &seqFakeExecutor{
		cfg: []stubCmd{
			{out: []byte(sessionLine), err: nil},
			{out: nil, err: nil},
			{out: nil, err: nil},
			{out: nil, err: exitCodeErr{code: 21}},
			{out: nil, err: nil},
		},
	}
	d := &initiatorDriver{tools: NewTools(ex)}
	if err := d.logout(iqn, "192.168.1.10"); err != nil {
		t.Fatal(err)
	}
	if err := d.logout(iqn, "192.168.1.10"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"iscsiadm", "-m", "session"},
		{"iscsiadm", "-m", "node", "--targetname", iqn, "--logout"},
		{"iscsiadm", "-m", "node", "--targetname", iqn, "--op", "delete"},
		{"iscsiadm", "-m", "session"},
		{"iscsiadm", "-m", "node", "--targetname", iqn, "--op", "delete"},
	}
	if len(ex.calls) != len(want) {
		t.Fatalf("calls: got %d want %d: %#v", len(ex.calls), len(want), ex.calls)
	}
	for i := range want {
		if len(ex.calls[i]) != len(want[i]) {
			t.Fatalf("call %d len: got %v want %v", i, ex.calls[i], want[i])
		}
		for j := range want[i] {
			if ex.calls[i][j] != want[i][j] {
				t.Fatalf("call %d arg %d: got %q want %q", i, j, ex.calls[i][j], want[i][j])
			}
		}
	}
}

func TestLogoutWithoutSessionStillDeletesNodeRecords(t *testing.T) {
	t.Parallel()
	iqn := "iqn.2000-01.com.synology:nas.pvc-orphan"
	ex := &seqFakeExecutor{
		cfg: []stubCmd{
			{out: nil, err: exitCodeErr{code: 21}},
			{out: nil, err: nil},
		},
	}
	d := &initiatorDriver{tools: NewTools(ex)}
	if err := d.logout(iqn, "192.168.1.10"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"iscsiadm", "-m", "session"},
		{"iscsiadm", "-m", "node", "--targetname", iqn, "--op", "delete"},
	}
	if len(ex.calls) != len(want) {
		t.Fatalf("calls: got %d want %d: %#v", len(ex.calls), len(want), ex.calls)
	}
	for i := range want {
		if len(ex.calls[i]) != len(want[i]) {
			t.Fatalf("call %d len: got %v want %v", i, ex.calls[i], want[i])
		}
		for j := range want[i] {
			if ex.calls[i][j] != want[i][j] {
				t.Fatalf("call %d arg %d: got %q want %q", i, j, ex.calls[i][j], want[i][j])
			}
		}
	}
}
