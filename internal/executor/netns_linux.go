package executor

import (
	"context"
	"fmt"
	"net"
	"os"
	goruntime "runtime"

	"golang.org/x/sys/unix"
)

// dialInNetns returns a dialer that opens connections from inside the
// network namespace of process pid (the container's init). A socket keeps
// the namespace it was created in, so only the socket() call needs the
// thread switched. Needs CAP_SYS_ADMIN (the agent runs as root).
func dialInNetns(pid int) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		type result struct {
			c   net.Conn
			err error
		}
		ch := make(chan result, 1)
		go func() {
			// The thread is unlocked only after switching back; if that
			// fails, the goroutine exits locked and Go discards the thread
			// rather than reuse one in the container's namespace.
			goruntime.LockOSThread()
			orig, err := os.Open("/proc/thread-self/ns/net")
			if err != nil {
				goruntime.UnlockOSThread()
				ch <- result{nil, err}
				return
			}
			defer orig.Close()
			target, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", pid))
			if err != nil {
				goruntime.UnlockOSThread()
				ch <- result{nil, err}
				return
			}
			defer target.Close()
			if err := unix.Setns(int(target.Fd()), unix.CLONE_NEWNET); err != nil {
				goruntime.UnlockOSThread()
				ch <- result{nil, fmt.Errorf("enter network namespace of pid %d: %w", pid, err)}
				return
			}
			var d net.Dialer
			c, derr := d.DialContext(ctx, network, addr)
			if unix.Setns(int(orig.Fd()), unix.CLONE_NEWNET) == nil {
				goruntime.UnlockOSThread()
			}
			ch <- result{c, derr}
		}()
		r := <-ch
		return r.c, r.err
	}
}
