package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noel2004/wsl_proxy/client"
	"github.com/noel2004/wsl_proxy/internal/testpipe"
)

func TestOptionValidation(t *testing.T) {
	for _, args := range [][]string{
		{"-listen", "0.0.0.0:55222"}, {"-listen", ":55222"}, {"-listen", "localhost:55222"},
		{"-pipe", `C:\file`}, {"-target", ""}, {"-max-sessions", "0"}, {"-open-timeout", "0"},
		{"-log-output", "file"}, {"-log-level", "verbose"}, {"-debug", "-log-level", "info"},
		{"-ssh-agent", "-pipe", `\\.\pipe\test`}, {"unexpected"},
	} {
		if _, err := parseOptions(args, io.Discard); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	if _, err := parseOptions([]string{"-help"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Fatal(err)
	}
}

func TestRunConfiguredPipeAndShutdown(t *testing.T) {
	fixture, err := testpipe.New(false)
	if err != nil {
		t.Fatal(err)
	}
	defer fixture.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	o, err := parseOptions([]string{"-listen", "127.0.0.1:0", "-pipe", fixture.Path, "-target", "custom"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		defer writer.Close()
		done <- serve(ctx, o, writer, io.Discard)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("CLI shutdown blocked")
		}
	})
	line, err := bufio.NewReader(reader).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	address := strings.TrimPrefix(strings.Fields(line)[0], "listening=")
	openCtx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	c, err := client.DialContext(openCtx, address, "custom", client.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	s, err := fixture.Accept()
	if err != nil {
		t.Fatal(err)
	}
	s.SetDeadline(time.Now().Add(3 * time.Second))
	echoDone := make(chan error, 1)
	payload := bytes.Repeat([]byte("custom pipe\x00"), 10000)
	go func() {
		got := make([]byte, len(payload))
		_, err := io.ReadFull(s, got)
		if err == nil {
			_, err = s.Write(got)
		}
		echoDone <- err
	}()
	if _, err = c.Write(payload); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err = io.ReadFull(c, got); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("reply: %v", err)
	}
	if err = <-echoDone; err != nil {
		t.Fatal(err)
	}
	// Cancel while both forwarding reads are waiting, then verify target EOF.
	cancel()
	if _, err = s.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("target shutdown: %v", err)
	}
}

func TestDefaultOptions(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "console"},
		{[]string{"-logon-task"}, "eventlog"},
		{[]string{"-logon-task", "-log-output", "file", "-log-dir", "logs"}, "file"},
	} {
		o, err := parseOptions(tc.args, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if o.listen != defaultListen || o.log.Output != tc.want {
			t.Fatalf("%v: unexpected options %+v", tc.args, o)
		}
	}
}

func TestBindFailureIsRecordedToFile(t *testing.T) {
	listener, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	dir := t.TempDir()
	o, err := parseOptions([]string{"-listen", listener.LocalAddr().String(), "-log-output", "file", "-log-dir", dir}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := serve(context.Background(), o, io.Discard, io.Discard); err == nil {
		t.Fatal("occupied port accepted")
	}
	data, err := os.ReadFile(filepath.Join(dir, "WSLProxy.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"event":"listen_failed"`, `"level":"ERROR"`, `excludedportrange`, `"event":"server_failed"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("missing %s: %s", want, data)
		}
	}
}
