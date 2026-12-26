package options

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"
)

// SetListener on a server that is running does not change what Stop closes: not nil, and not
// another listener.
func TestSetListenerWhileRunning(t *testing.T) {
	captureLog(t)
	listen := func() net.Listener {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	for _, name := range protocolNames {
		for _, with := range []string{"nil", "another one"} {
			h, used := newProtocol(t, name, on(freePort(t))), listen()
			h.SetListener(used)
			if err := h.Start(context.Background()); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			time.Sleep(50 * time.Millisecond)
			if with == "nil" {
				h.SetListener(nil)
			} else {
				other := listen()
				defer other.Close()
				h.SetListener(other)
			}
			err := func() (err error) {
				defer func() {
					if v := recover(); v != nil {
						err = fmt.Errorf("panic: %v", v)
					}
				}()
				return stopWithin(h, 2*time.Second)
			}()
			if err != nil {
				t.Errorf("%s, given %s: Stop: %v", name, with, err)
			}
			if c, err := net.DialTimeout("tcp", used.Addr().String(), time.Second); err == nil {
				c.Close()
				t.Errorf("%s, given %s: the port is still open after Stop", name, with)
			}
			_ = used.Close()
		}
	}
}
