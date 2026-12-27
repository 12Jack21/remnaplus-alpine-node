package xray

import (
	"errors"
	"fmt"

	"log"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	managedAccessLogName = "access.log"
	managedErrorLogName  = "error.log"

	logFailureReportInterval = time.Minute
)

// A variable so tests do not have to wait.
var logReopenInterval = time.Second

type managedLogPump struct {
	pipePath string
	reader   *os.File
	done     chan struct{}
}

func configureManagedLogPaths(config map[string]any, logDir string) []*managedLogPump {
	logConfig, ok := config["log"].(map[string]any)
	if !ok {
		return nil
	}
	pumps := make([]*managedLogPump, 0, 2)
	for _, item := range []struct {
		key  string
		name string
	}{
		{key: "access", name: managedAccessLogName},
		{key: "error", name: managedErrorLogName},
	} {
		path, ok := logConfig[item.key].(string)
		if !ok || path != filepath.Join(logDir, item.name) {
			continue
		}
		pipePath := filepath.Join(logDir, "."+item.name+".pipe")
		logConfig[item.key] = pipePath
		pumps = append(pumps, &managedLogPump{pipePath: pipePath, done: make(chan struct{})})
	}
	return pumps
}

func (p *managedLogPump) start(activePath string) error {
	if err := os.Remove(p.pipePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syscall.Mkfifo(p.pipePath, 0o640); err != nil {
		return fmt.Errorf("create managed log fifo: %w", err)
	}
	writer, err := openSegmentedLogWriter(activePath, maxLogSize)
	if err != nil {
		_ = os.Remove(p.pipePath)
		return err
	}
	fd, err := syscall.Open(p.pipePath, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		_ = writer.Close()
		_ = os.Remove(p.pipePath)
		return err
	}
	// Register the nonblocking FIFO with Go's poller. Verify that deadlines
	// can interrupt an idle read before handing the pipe to Xray.
	reader := os.NewFile(uintptr(fd), p.pipePath)
	if err := reader.SetReadDeadline(time.Time{}); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		_ = os.Remove(p.pipePath)
		return fmt.Errorf("managed log fifo deadline: %w", err)
	}
	p.reader = reader
	go func() {
		defer close(p.done)
		output := &resilientLogOutput{path: activePath, writer: writer}
		defer output.close()
		defer os.Remove(p.pipePath)
		defer reader.Close()
		buffer := make([]byte, 64*1024)
		for {
			n, err := reader.Read(buffer)
			if n > 0 {
				output.write(buffer[:n])
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				break
			}
			if err != nil {
				return
			}
		}
		// The deadline can win a race with the final write. The descriptor
		// stays nonblocking and owned by this goroutine until reader.Close.
		for {
			n, err := syscall.Read(fd, buffer)
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if n <= 0 {
				return
			}
			output.write(buffer[:n])
		}
	}()
	return nil
}

// resilientLogOutput drops log data while the disk refuses it instead of ending the pump. A
// stopped pump would leave Xray writing into a pipe that nobody reads.
type resilientLogOutput struct {
	path       string
	writer     *segmentedLogWriter
	openedAt   time.Time
	reportedAt time.Time
}

func (o *resilientLogOutput) write(data []byte) {
	if o.writer == nil {
		if time.Since(o.openedAt) < logReopenInterval {
			return
		}
		o.openedAt = time.Now()
		// Opening also finishes a rotation that failed halfway.
		writer, err := openSegmentedLogWriter(o.path, maxLogSize)
		if err != nil {
			o.report(err)
			return
		}
		o.writer = writer
	}
	if _, err := o.writer.Write(data); err != nil {
		o.report(err)
		o.close()
	}
}

func (o *resilientLogOutput) report(err error) {
	if time.Since(o.reportedAt) < logFailureReportInterval {
		return
	}
	o.reportedAt = time.Now()
	log.Printf("warning: dropping Xray log lines for %s: %v", o.path, err)
}

func (o *resilientLogOutput) close() {
	if o.writer != nil {
		_ = o.writer.Close()
		o.writer = nil
	}
}

func (p *managedLogPump) close() {
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.reader.SetReadDeadline(time.Now())
	<-p.done
}
