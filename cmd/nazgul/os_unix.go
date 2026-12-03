//go:build !windows

package main

import (
	"context"
	"net"
	"os"
	"os/exec"
)

func hideWindow(cmd *exec.Cmd) {}

func dialDocker(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	sock := "/var/run/docker.sock"
	if h := os.Getenv("DOCKER_HOST"); len(h) > 7 && h[:7] == "unix://" {
		sock = h[7:]
	}
	return d.DialContext(ctx, "unix", sock)
}
