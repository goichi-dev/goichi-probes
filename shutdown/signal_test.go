//go:build !windows

package shutdown

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

const (
	caseEnv = "SHUTDOWN_CASE"
	portEnv = "SHUTDOWN_PORT"
	stopEnv = "SHUTDOWN_STOP"

	workTime = 800 * time.Millisecond
)

func TestMain(m *testing.M) {
	mode := os.Getenv(caseEnv)
	if mode == "" {
		os.Exit(m.Run())
	}
	server := goichi.ServerConfig{Multiprocess: mode != "single"}
	if mode == "children" {
		server.NumChildren = 2
	}
	app := goichi.New(goichi.Config{Server: server})
	app.OnShutdown(func() { fmt.Println("HOOK", os.Getpid()) })
	app.GET("/ok", func(c goichi.Context) error { return c.JSON("ok") })
	app.GET("/stop", func(c goichi.Context) error {
		go func() { _ = app.Stop() }()
		return c.JSON(os.Getpid())
	})
	if os.Getenv(stopEnv) != "" && app.IsMaster() {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			_ = app.Stop()
		}()
	}
	work := func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(workTime):
			return nil
		}
	}
	app.GET("/work", func(c goichi.Context) error {
		if err := work(c.Context()); err != nil {
			return err
		}
		return c.JSON("done")
	})
	app.GET("/limited", func(c goichi.Context) error {
		if err := work(c.Context()); err != nil {
			return err
		}
		return c.JSON("done")
	}, middleware.Timeout(5*time.Second))
	app.GET("/nethttp", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := work(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})))
	fmt.Println("PID", os.Getpid())
	if err := app.ListenGraceful("127.0.0.1:" + os.Getenv(portEnv)); err != nil {
		fmt.Println("ERROR", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// The process that was started ends every process it started, told to by a signal or by
// Stop in its own code, which it calls here when its standard input is closed. Without
// NumChildren it starts GOMAXPROCS processes, which is what a container may use, and not
// one for every CPU of the machine.
func TestSignalStopsEveryProcess(t *testing.T) {
	for _, tt := range []struct {
		mode      string
		processes int
		signal    bool
	}{{"single", 1, true}, {"children", 3, true}, {"single", 1, false}, {"children", 3, false}, {"counted", 3, true}} {
		processes := tt.processes
		t.Run(fmt.Sprintf("%s signal=%v", tt.mode, tt.signal), func(t *testing.T) {
			port := freePort(t)
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), caseEnv+"="+tt.mode, portEnv+"="+strconv.Itoa(port), stopEnv+"=1")
			if tt.mode == "counted" {
				cmd.Env = append(cmd.Env, "GOMAXPROCS=2")
			}
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			lines := bufio.NewScanner(out)
			var pids []int
			for len(pids) < processes && lines.Scan() {
				if s, ok := strings.CutPrefix(lines.Text(), "PID "); ok {
					pid, _ := strconv.Atoi(s)
					pids = append(pids, pid)
				}
			}
			t.Cleanup(func() {
				for _, pid := range pids {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			reachable(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			time.Sleep(200 * time.Millisecond)
			if !tt.signal {
				_ = in.Close()
			} else if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			hooks := 0
			for lines.Scan() {
				if strings.HasPrefix(lines.Text(), "HOOK ") {
					hooks++
				}
			}
			if err := cmd.Wait(); err != nil {
				t.Errorf("the process ended with %v", err)
			}
			if hooks != processes {
				t.Errorf("%d processes ran the shutdown hook, want %d", hooks, processes)
			}
			for _, pid := range pids {
				if syscall.Kill(pid, 0) == nil {
					t.Errorf("process %d is still running", pid)
				}
			}
			if !closed(net.JoinHostPort("127.0.0.1", strconv.Itoa(port))) {
				t.Error("the port is still open")
			}
		})
	}
}

// Stop in a handler ends the process that runs it, and the first process starts
// another: the README sends whoever wants to stop them all to the first one.
func TestStopInAChildReplacesIt(t *testing.T) {
	port := freePort(t)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), caseEnv+"=children", portEnv+"="+strconv.Itoa(port))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(out)
	var pids []int
	started := func(n int) {
		for len(pids) < n && lines.Scan() {
			if s, ok := strings.CutPrefix(lines.Text(), "PID "); ok {
				pid, _ := strconv.Atoi(s)
				pids = append(pids, pid)
			}
		}
	}
	started(3)
	t.Cleanup(func() {
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	reachable(t, addr)
	time.Sleep(200 * time.Millisecond)
	if got := get(addr, "/stop"); got != 200 {
		t.Errorf("the client that asked for the stop got %d, want 200", got)
	}
	started(4)
	if len(pids) != 4 {
		t.Fatal("no process took the place of the one that stopped")
	}
	reachable(t, addr)
	time.Sleep(200 * time.Millisecond)
	if got := get(addr, "/ok"); got != 200 {
		t.Errorf("after one process was replaced a request got %d", got)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	for lines.Scan() {
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("the process ended with %v", err)
	}
	for _, pid := range pids {
		if syscall.Kill(pid, 0) == nil {
			t.Errorf("process %d is still running", pid)
		}
	}
}

// A deploy stops the processes while they answer. systemd and container
// runtimes signal every process at once, others only the first one.
func TestSignalLetsRequestsFinish(t *testing.T) {
	for _, tt := range []struct {
		mode      string
		processes int
		everyone  bool
	}{{"single", 1, false}, {"children", 3, false}, {"children", 3, true}} {
		t.Run(fmt.Sprintf("%s everyone=%v", tt.mode, tt.everyone), func(t *testing.T) {
			port := freePort(t)
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), caseEnv+"="+tt.mode, portEnv+"="+strconv.Itoa(port))
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			lines := bufio.NewScanner(out)
			var pids []int
			for len(pids) < tt.processes && lines.Scan() {
				if s, ok := strings.CutPrefix(lines.Text(), "PID "); ok {
					pid, _ := strconv.Atoi(s)
					pids = append(pids, pid)
				}
			}
			t.Cleanup(func() {
				for _, pid := range pids {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
			reachable(t, addr)
			time.Sleep(200 * time.Millisecond)

			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			var wg sync.WaitGroup
			for _, path := range []string{"/work", "/limited", "/nethttp"} {
				for range 8 {
					wg.Go(func() {
						res, err := client.Get("http://" + addr + path)
						if err != nil {
							t.Errorf("%s: %v", path, err)
							return
						}
						_ = res.Body.Close()
						if res.StatusCode != http.StatusOK {
							t.Errorf("%s: %s", path, res.Status)
						}
					})
				}
			}
			time.Sleep(workTime / 2)
			for i, pid := range pids {
				if i == 0 || tt.everyone {
					if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
						t.Error(err)
					}
				}
			}
			wg.Wait()
			for lines.Scan() {
				if s, ok := strings.CutPrefix(lines.Text(), "PID "); ok {
					t.Errorf("process %s was started during the shutdown", s)
					pid, _ := strconv.Atoi(s)
					pids = append(pids, pid)
				}
			}
			if err := cmd.Wait(); err != nil {
				t.Errorf("the process ended with %v", err)
			}
			for _, pid := range pids {
				if syscall.Kill(pid, 0) == nil {
					t.Errorf("process %d is still running", pid)
				}
			}
		})
	}
}
