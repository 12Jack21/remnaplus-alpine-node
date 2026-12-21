package xray

import (
	"errors"
	"fmt"
	"io"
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
	stop     chan struct{}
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
		pumps = append(pumps, &managedLogPump{pipePath: pipePath, stop: make(chan struct{}), done: make(chan struct{})})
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
	fd, err := syscall.Open(p.pipePath, syscall.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		_ = writer.Close()
		_ = os.Remove(p.pipePath)
		return err
	}
	go func() {
		defer close(p.done)
		output := &resilientLogOutput{path: activePath, writer: writer}
		defer output.close()
		defer os.Remove(p.pipePath)
		defer syscall.Close(fd)
		buffer := make([]byte, 64*1024)
		stopping := false
		for {
			select {
			case <-p.stop:
				stopping = true
			default:
			}
			n, readErr := syscall.Read(fd, buffer)
			if n > 0 {
				output.write(buffer[:n])
			}
			if readErr != nil {
				if errors.Is(readErr, syscall.EAGAIN) || errors.Is(readErr, syscall.EWOULDBLOCK) {
					if stopping {
						return
					}
					select {
					case <-p.stop:
						// Lines written since the last read are still in the pipe: read once more.
						stopping = true
						continue
					case <-time.After(20 * time.Millisecond):
						continue
					}
				}
				if !errors.Is(readErr, io.EOF) {
					return
				}
				return
			}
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
	close(p.stop)
	<-p.done
}
