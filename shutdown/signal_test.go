//go:build !windows

package shutdown

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
)

const (
	caseEnv = "SHUTDOWN_CASE"
	portEnv = "SHUTDOWN_PORT"
)

func TestMain(m *testing.M) {
	mode := os.Getenv(caseEnv)
	if mode == "" {
		os.Exit(m.Run())
	}
	app := goichi.New(goichi.Config{Server: goichi.ServerConfig{Multiprocess: mode == "children", NumChildren: 2}})
	app.OnShutdown(func() { fmt.Println("HOOK", os.Getpid()) })
	app.GET("/ok", func(c *goichi.Context) error { return c.JSON("ok") })
	fmt.Println("PID", os.Getpid())
	if err := app.ListenGraceful("127.0.0.1:" + os.Getenv(portEnv)); err != nil {
		fmt.Println("ERROR", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestSignalStopsEveryProcess(t *testing.T) {
	for mode, processes := range map[string]int{"single": 1, "children": 3} {
		t.Run(mode, func(t *testing.T) {
			port := freePort(t)
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), caseEnv+"="+mode, portEnv+"="+strconv.Itoa(port))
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
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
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
