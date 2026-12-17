package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		slog.Error("apaste stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) == 2 && os.Args[1] == "hash-password" {
		input, err := io.ReadAll(io.LimitReader(os.Stdin, 1026))
		if err != nil {
			return err
		}
		hash, err := passwordHash(strings.TrimSuffix(strings.TrimSuffix(string(input), "\n"), "\r"))
		if err != nil {
			return err
		}
		fmt.Println(hash)
		return nil
	}
	if len(os.Args) != 1 && (len(os.Args) != 3 || os.Args[1] != "import-files") {
		return errors.New("usage: apaste [hash-password | import-files DATA_DIR]")
	}
	c, err := loadConfig()
	if err != nil {
		return err
	}
	s, err := openDatabase(c.DatabaseDSN)
	if err != nil {
		return err
	}
	defer s.db.Close()
	if len(os.Args) == 3 {
		count, err := s.importFiles(os.Args[2])
		if err != nil {
			return err
		}
		fmt.Printf("Imported %d pastes and settings. Original files were not changed.\n", count)
		return nil
	}
	if err := s.cleanup(time.Now()); err != nil {
		return fmt.Errorf("initial expiry cleanup: %w", err)
	}
	a, err := newApp(c, s)
	if err != nil {
		return err
	}
	httpListener, err := net.Listen("tcp", c.HTTPAddr)
	if err != nil {
		return err
	}
	defer httpListener.Close()
	tcpListener, err := net.Listen("tcp", c.TCPAddr)
	if err != nil {
		return err
	}
	defer tcpListener.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	server := &http.Server{
		Handler: a.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: c.UploadTimeout,
		WriteTimeout: c.UploadTimeout + 10*time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	workers.Go(func() {
		err := server.Serve(&boundedListener{Listener: httpListener, slots: make(chan struct{}, c.MaxConnections)})
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
		}
	})
	workers.Go(func() {
		err := a.serveTCP(tcpListener)
		if err != nil && !errors.Is(err, net.ErrClosed) {
			errs <- err
		}
	})
	workers.Go(func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if err := s.cleanup(now); err != nil {
					slog.Error("expiry cleanup failed", "error", err)
				}
			}
		}
	})
	slog.Info("apaste ready", "http", httpListener.Addr(), "tcp", tcpListener.Addr(), "public_url", c.PublicURL)
	if strings.HasPrefix(c.PublicURL, "http://") {
		slog.Warn("HTTP public URL: admin cookies are not Secure; use HTTPS in production")
	}
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	stop()
	tcpListener.Close()
	shutdown, cancel := context.WithTimeout(context.Background(), c.UploadTimeout+5*time.Second)
	defer cancel()
	if shutdownErr := server.Shutdown(shutdown); shutdownErr != nil {
		slog.Error("HTTP shutdown failed", "error", shutdownErr)
		server.Close()
	}
	workers.Wait()
	return err
}

func (a *app) serveTCP(listener net.Listener) error {
	slots := make(chan struct{}, a.cfg.MaxConnections)
	var workers sync.WaitGroup
	defer workers.Wait()
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		select {
		case slots <- struct{}{}:
			workers.Go(func() {
				defer func() { <-slots }()
				defer conn.Close()
				a.handleTCP(conn)
			})
		default:
			// Reject immediately rather than letting an extra client hold a worker.
			conn.Close()
		}
	}
}

func (a *app) tcpError(conn net.Conn, err error) {
	var public *publicError
	message := "Internal server error."
	if errors.As(err, &public) {
		message = public.Message
	} else {
		slog.Error("TCP upload failed", "error", err)
	}
	conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	fmt.Fprintln(conn, "ERROR: "+message)
}

func (a *app) handleTCP(conn net.Conn) {
	if err := a.allowUpload(remoteIP(conn.RemoteAddr().String())); err != nil {
		a.tcpError(conn, err)
		return
	}
	cfg, err := a.store.settingsSnapshot()
	if err != nil {
		a.tcpError(conn, err)
		return
	}
	text, err := readTCP(conn, cfg.MaxPasteBytes, a.cfg.IdleTimeout, a.cfg.UploadTimeout)
	if err != nil {
		a.tcpError(conn, err)
		return
	}
	p, err := a.store.create(string(text))
	if err != nil {
		a.tcpError(conn, err)
		return
	}
	slog.Info("paste created", "id", p.ID, "bytes", p.Size, "transport", "tcp")
	conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if _, err := fmt.Fprintln(conn, a.cfg.PublicURL+"/"+p.ID); err != nil {
		slog.Warn("write TCP result", "id", p.ID, "error", err)
	}
}

func readTCP(conn net.Conn, limit int64, idle, total time.Duration) ([]byte, error) {
	deadline := time.Now().Add(total)
	var result []byte
	buf := make([]byte, 32<<10)
	for {
		now := time.Now()
		if !now.Before(deadline) {
			return nil, &publicError{408, "Upload took too long."}
		}
		conn.SetReadDeadline(minTime(now.Add(idle), deadline))
		n, err := conn.Read(buf)
		chunk := buf[:n]
		terminated := false
		if pos := bytes.IndexByte(chunk, 0); pos >= 0 {
			chunk = chunk[:pos]
			terminated = true
		}
		if int64(len(result))+int64(len(chunk)) > limit {
			return nil, &publicError{413, "Paste exceeds the configured size limit."}
		}
		result = append(result, chunk...)
		if terminated || errors.Is(err, io.EOF) {
			return result, nil
		}
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() && time.Now().Before(deadline) && len(result) > 0 {
				// Fiche-style clients may leave their write side open after stdin ends.
				return result, nil
			}
			return nil, &publicError{408, "Upload timed out or the connection failed."}
		}
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
