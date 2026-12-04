package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/hpcloud/tail"
	"github.com/quic-go/quic-go"
)

var (
	filePath   = flag.String("file", "log.txt", "File to tail")
	serverAddr = flag.String("server", "neo.nullferatu.com:5140", "QUIC server address")
)

type SyslogLine struct {
	Timestamp string `json:"timestamp"`
	Hostname  string `json:"hostname"`
	Program   string `json:"program"`
	Pid       int    `json:"pid"`
	Message   string `json:"message"`
}

type App struct {
	Conn      *quic.Conn
	InputFile string
	Hostname  string
	Pid       int
}

func (a *App) TailAndProcess(ctx context.Context) error {
	t, err := tail.TailFile(a.InputFile, tail.Config{
		Follow:   true,
		ReOpen:   true,
		Poll:     false,
		Location: &tail.SeekInfo{Offset: 0, Whence: 2},
		Logger:   log.New(os.Stderr, "[tail] ", log.LstdFlags),
	})
	if err != nil {
		return fmt.Errorf("error starting tail on %s: %w", a.InputFile, err)
	}
	defer func() {
		_ = t.Stop()
		t.Cleanup()
	}()

	streamCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	stream, err := a.Conn.OpenStreamSync(streamCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("error opening QUIC stream: %w", err)
	}
	defer stream.Close()

	log.Println("Stream opened, sending logs...")

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	writeWithDeadline := func(payload []byte) error {
		if err := stream.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return fmt.Errorf("failed setting write deadline: %w", err)
		}
		if _, err := stream.Write(payload); err != nil {
			return fmt.Errorf("stream write failed: %w", err)
		}
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			log.Println("Shutdown signal received, closing stream...")
			return nil

		case line, ok := <-t.Lines:
			if !ok {
				return fmt.Errorf("tail lines channel closed unexpectedly")
			}
			if line.Err != nil {
				log.Printf("Tail error: %v", line.Err)
				continue
			}

			trimmedLine := strings.TrimSpace(line.Text)
			if len(trimmedLine) > 0 && trimmedLine[0] == '{' {
				if err := writeWithDeadline([]byte(trimmedLine + "\n")); err != nil {
					return err
				}
				continue
			}

			sl := SyslogLine{
				Timestamp: time.Now().Format(time.RFC3339),
				Hostname:  a.Hostname,
				Program:   "teller",
				Pid:       a.Pid,
				Message:   line.Text,
			}

			data, err := json.Marshal(sl)
			if err != nil {
				log.Printf("Error marshalling JSON: %v", err)
				continue
			}
			data = append(data, '\n')

			if err := writeWithDeadline(data); err != nil {
				return err
			}

		case <-ticker.C:
			if err := writeWithDeadline([]byte("|beat|\n")); err != nil {
				return fmt.Errorf("heartbeat failed: %w", err)
			}
		}
	}
}

func (a *App) InitQUICConnection(ctx context.Context, addr string) error {
	tlsConf := &tls.Config{
		InsecureSkipVerify: true, // Kept for your testing environment
		NextProtos:         []string{"rider-protocol"},
	}

	quicConf := &quic.Config{
		KeepAlivePeriod: 10 * time.Second,
		MaxIdleTimeout:  1 * time.Minute,
	}

	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	conn, err := quic.DialAddr(dialCtx, addr, tlsConf, quicConf)
	if err != nil {
		return fmt.Errorf("error dialing QUIC: %w", err)
	}
	a.Conn = conn
	return nil
}

func main() {
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	hostname, _ := os.Hostname()
	app := &App{
		InputFile: *filePath,
		Hostname:  hostname,
		Pid:       os.Getpid(),
	}

	for {
		if ctx.Err() != nil {
			log.Println("Exiting teller.")
			return
		}

		log.Printf("Connecting to QUIC server at %s...", *serverAddr)
		if err := app.InitQUICConnection(ctx, *serverAddr); err != nil {
			log.Printf("Failed to initialize QUIC connection: %v (retrying in 5s)", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}

		log.Printf("Tailing file: %s", app.InputFile)
		err := app.TailAndProcess(ctx)
		_ = app.Conn.CloseWithError(0, "session ended")

		if ctx.Err() != nil {
			log.Println("Clean shutdown complete.")
			return
		}

		if err != nil {
			log.Printf("Session interrupted: %v (reconnecting in 3s)", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}
