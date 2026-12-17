package cli

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/master"
)

func TestForwardStream(t *testing.T) {
	_, w, data, id := sessionEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(10 * time.Second))
		payload, _ := io.ReadAll(c)
		c.Write(payload)
	}()
	worker := agent.RuncExec{InstanceIP: func(s string) (netip.Addr, bool) { return netip.MustParseAddr("127.0.0.1"), s == id }}
	go (&agent.LogServer{API: w, Dir: filepath.Join(data, "instances"), Session: worker.Session}).Run(ctx)
	c, _ := connect(&client.Options{}, io.Discard)
	if c == nil {
		t.Fatal("connect")
	}
	var targets master.ForwardTargets
	if err := c.JSON(ctx, "GET", "/api/v1/port-forward?kind=instance&name="+id+"&port=80", nil, &targets); err != nil || len(targets.IDs) != 1 {
		t.Fatalf("%+v %v", targets, err)
	}
	local, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	peer, err := net.Dial("tcp", local.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	peer.SetDeadline(time.Now().Add(12 * time.Second))
	conn, err := local.Accept()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- forwardStream(ctx, c, conn, id, ln.Addr().(*net.TCPAddr).Port); conn.Close() }()
	payload := bytes.Repeat([]byte{0, 255, 1, 5}, 20000)
	if _, err := peer.Write(payload); err != nil {
		t.Fatal(err)
	}
	peer.(*net.TCPConn).CloseWrite()
	got, err := io.ReadAll(peer)
	if streamErr := <-done; streamErr != nil {
		t.Fatal(streamErr)
	}
	if err != nil || !bytes.Equal(payload, got) {
		t.Fatalf("received %d bytes: %v", len(got), err)
	}
}
func TestForwardInvalid(t *testing.T) {
	for _, args := range [][]string{{"service/web", "0:80"}, {"instance/foo", "80:65536"}, {"bad/web", "80:80"}, {"workload/", "8080:80"}} {
		if runForward(args, io.Discard, io.Discard) == 0 {
			t.Fatal(args)
		}
	}
}

func TestForwardRotation(t *testing.T) {
	var cursor forwardCursor
	initial := master.ForwardTargets{IDs: []string{"a", "b"}, Port: 3000}
	current := initial
	resolve := func() (master.ForwardTargets, error) { return current, nil }
	for i, want := range []string{"a", "b", "a", "c"} {
		if i == 3 {
			current.IDs = []string{"c"}
		}
		id, port, err := cursor.pick("service", initial, resolve)
		if err != nil || id != want || port != 3000 {
			t.Fatalf("connection %d: %s %d %v", i, id, port, err)
		}
	}
	for _, kind := range []string{"workload", "instance"} {
		id, _, err := cursor.pick(kind, initial, nil)
		if err != nil || id != "a" {
			t.Fatalf("%s: %s %v", kind, id, err)
		}
	}
}
