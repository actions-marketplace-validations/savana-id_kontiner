package cli

import (
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSystemdRequiresNotifySocket(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	for _, args := range [][]string{{"master", "serve", "--systemd"}, {"worker", "run", "--systemd"}} {
		code, _, stderr := run(args...)
		if code != 2 || !strings.Contains(stderr, "NOTIFY_SOCKET") {
			t.Fatalf("%v: exit %d, stderr %q", args, code, stderr)
		}
	}
}

func TestSystemdReadyNotification(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "notify.sock")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: socket, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	t.Setenv("NOTIFY_SOCKET", socket)
	if err := notifySystemdReady(); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var message [64]byte
	n, _, err := conn.ReadFromUnix(message[:])
	if err != nil || string(message[:n]) != "READY=1" {
		t.Fatalf("notification %q, error %v", message[:n], err)
	}
}
