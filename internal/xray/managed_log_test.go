package xray

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConfigureManagedLogPathsOnlyRewritesRecognizedDestinations(t *testing.T) {
	dir := t.TempDir()
	config := map[string]any{"log": map[string]any{
		"access": filepath.Join(dir, "access.log"),
		"error":  "/custom/error.log",
	}}
	pumps := configureManagedLogPaths(config, dir)
	if len(pumps) != 1 {
		t.Fatalf("pumps=%d, want 1", len(pumps))
	}
	logConfig := config["log"].(map[string]any)
	if logConfig["access"] != filepath.Join(dir, ".access.log.pipe") {
		t.Fatalf("managed access path=%v", logConfig["access"])
	}
	if logConfig["error"] != "/custom/error.log" {
		t.Fatalf("custom error path was rewritten: %v", logConfig["error"])
	}
}

func TestManagedLogPumpDrainsIntoActiveFile(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, ".access.log.pipe")
	pump := &managedLogPump{pipePath: pipe, done: make(chan struct{})}
	if err := pump.start(filepath.Join(dir, "access.log")); err != nil {
		t.Fatal(err)
	}
	fd, err := os.OpenFile(pipe, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fd.Write([]byte("managed line\n")); err != nil {
		t.Fatal(err)
	}
	_ = fd.Close()
	pump.close()
	data, err := os.ReadFile(filepath.Join(dir, "access.log"))
	if err != nil || string(data) != "managed line\n" {
		t.Fatalf("active data=%q err=%v", data, err)
	}
}

// Xray's last lines arrive while the pump waits for readiness, right before it is stopped.
func TestManagedLogPumpKeepsLinesWrittenJustBeforeStop(t *testing.T) {
	for attempt := 0; attempt < 20; attempt++ {
		dir := t.TempDir()
		pipe := filepath.Join(dir, ".access.log.pipe")
		pump := &managedLogPump{pipePath: pipe, done: make(chan struct{})}
		if err := pump.start(filepath.Join(dir, "access.log")); err != nil {
			t.Fatal(err)
		}
		fd, err := os.OpenFile(pipe, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
		if _, err := fd.Write([]byte("last line\n")); err != nil {
			t.Fatal(err)
		}
		_ = fd.Close()
		pump.close()
		data, err := os.ReadFile(filepath.Join(dir, "access.log"))
		if err != nil || string(data) != "last line\n" {
			t.Fatalf("attempt %d: active data=%q err=%v", attempt, data, err)
		}
	}
}

// A full disk or an unwritable path must not end the pump: Xray keeps writing into the pipe.
func TestResilientLogOutputRecoversAfterWriteFailure(t *testing.T) {
	previous := logReopenInterval
	logReopenInterval = 0
	t.Cleanup(func() { logReopenInterval = previous })

	path := filepath.Join(t.TempDir(), "access.log")
	writer, err := openSegmentedLogWriter(path, maxLogSize)
	if err != nil {
		t.Fatal(err)
	}
	output := &resilientLogOutput{path: path, writer: writer}
	output.write([]byte("before\n"))

	_ = writer.file.Close() // The next write fails, as it does after a failed rotation.
	output.write([]byte("lost\n"))
	if output.writer != nil {
		t.Fatal("the failed writer was kept")
	}
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	output.write([]byte("lost too\n"))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".moved", path); err != nil {
		t.Fatal(err)
	}

	output.write([]byte("after\n"))
	output.close()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "before\nafter\n" {
		t.Fatalf("active data=%q err=%v", data, err)
	}
}

func TestIdlePumpStopsWithoutWriter(t *testing.T) {
	dir := t.TempDir()
	p := &managedLogPump{pipePath: filepath.Join(dir, ".fifo"), done: make(chan struct{})}
	if err := p.start(filepath.Join(dir, "access.log")); err != nil {
		t.Fatal(err)
	}
	go p.close()
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
		t.Fatal("idle FIFO did not stop")
	}
	p.close()
	if _, err := os.Stat(p.pipePath); !os.IsNotExist(err) {
		t.Fatalf("leftover pipe: %v", err)
	}
}

func TestStartupLogFailureClosesPumps(t *testing.T) {
	for _, name := range []string{"xray.out.log", "xray.err.log"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
				t.Fatal(err)
			}
			m := &Manager{logDir: dir}
			pumps := configureManagedLogPaths(map[string]any{"log": map[string]any{"access": filepath.Join(dir, "access.log"), "error": filepath.Join(dir, "error.log")}}, dir)
			if _, err := m.startProcessLocked(pumps); err == nil {
				t.Fatal("expected log open error")
			}
			for _, p := range pumps {
				select {
				case <-p.done:
				default:
					t.Fatal("reader still running")
				}
				if _, err := os.Stat(p.pipePath); !os.IsNotExist(err) {
					t.Fatalf("pipe left behind: %v", err)
				}
			}
		})
	}
}
