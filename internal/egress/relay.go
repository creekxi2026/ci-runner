package egress

import (
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creekxi2026/ci-runner/internal/egressdiag"
)

type closeWriter interface {
	CloseWrite() error
}

func closeWrite(c net.Conn) error {
	if cw, ok := c.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return nil
}

func isBenignHalfCloseErr(err error) bool {
	return errors.Is(err, syscall.ENOTCONN) || errors.Is(err, net.ErrClosed)
}

type relayResult struct {
	bytesClientToServer int64
	bytesServerToClient int64
	eofDirections       []string
	closeReason         string
	closeDirection      string
	errorType           string
	lastIO              time.Time
	responseStarted     bool
}

// relay performs concurrent bidirectional half-close streaming between client and server
// with a shared idle timeout covering both blocked reads and stalled writes.
func (p *Proxy) relay(client, server net.Conn, initialResponseStarted bool) relayResult {
	idleTimeout := p.relayIdleTimeout()
	now := p.now()
	res := relayResult{
		eofDirections:   []string{},
		closeReason:     egressdiag.ReasonEOF,
		closeDirection:  egressdiag.DirBoth,
		lastIO:          now,
		responseStarted: initialResponseStarted,
	}

	var mu sync.Mutex
	var firstErr error
	var firstErrDir string
	var idleTimedOut atomic.Bool
	var halfClosedCount int

	activity := make(chan struct{}, 1)
	done := make(chan struct{})

	signalActivity := func() {
		select {
		case activity <- struct{}{}:
		default:
		}
	}

	// Idle watchdog: terminates both connections if no full write completes within idleTimeout.
	var watchdogWG sync.WaitGroup
	watchdogWG.Add(1)
	go func() {
		defer watchdogWG.Done()
		timer := time.NewTimer(idleTimeout)
		defer timer.Stop()
		for {
			select {
			case <-done:
				return
			case <-activity:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(idleTimeout)
			case <-timer.C:
				idleTimedOut.Store(true)
				_ = client.Close()
				_ = server.Close()
				return
			}
		}
	}()

	pump := func(src, dst net.Conn, direction string) {
		buf := make([]byte, 64*1024)
		for {
			n, rerr := src.Read(buf)
			if n > 0 {
				if direction == egressdiag.DirServer {
					mu.Lock()
					res.responseStarted = true
					mu.Unlock()
				}
				if err := writeFull(dst, buf[:n]); err != nil {
					if !idleTimedOut.Load() {
						mu.Lock()
						if firstErr == nil {
							firstErr = err
							firstErrDir = direction
						}
						mu.Unlock()
						_ = client.Close()
						_ = server.Close()
					}
					return
				}
				mu.Lock()
				if direction == egressdiag.DirClient {
					res.bytesClientToServer += int64(n)
				} else {
					res.bytesServerToClient += int64(n)
				}
				res.lastIO = p.now()
				mu.Unlock()
				signalActivity()
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					mu.Lock()
					res.eofDirections = append(res.eofDirections, direction)
					halfClosedCount++
					bothDone := halfClosedCount >= 2
					mu.Unlock()
					if err := closeWrite(dst); err != nil {
						if !isBenignHalfCloseErr(err) || (!bothDone && !errors.Is(err, syscall.ENOTCONN)) {
							if !idleTimedOut.Load() {
								mu.Lock()
								if firstErr == nil {
									firstErr = err
									firstErrDir = direction
								}
								mu.Unlock()
								_ = client.Close()
								_ = server.Close()
							}
						}
					}
					return
				}
				if !idleTimedOut.Load() {
					mu.Lock()
					if firstErr == nil {
						firstErr = rerr
						firstErrDir = direction
					}
					mu.Unlock()
					_ = client.Close()
					_ = server.Close()
				}
				return
			}
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		pump(client, server, egressdiag.DirClient)
	}()
	go func() {
		defer wg.Done()
		pump(server, client, egressdiag.DirServer)
	}()
	wg.Wait()
	close(done)
	watchdogWG.Wait()

	if idleTimedOut.Load() {
		res.closeReason = egressdiag.ReasonIdleTimeout
		res.closeDirection = egressdiag.DirBoth
		res.errorType = egressdiag.ErrTimeout
	} else if firstErr != nil {
		res.closeReason = egressdiag.ReasonError
		res.closeDirection = firstErrDir
		res.errorType = ClassifyError(firstErr)
	} else {
		res.closeReason = egressdiag.ReasonEOF
		res.closeDirection = egressdiag.DirBoth
		res.errorType = ""
	}
	return res
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}
