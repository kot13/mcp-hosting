package notify

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestSMTPMailerHonorsAttemptContextAfterConnecting(t *testing.T) {
	for _, test := range []struct {
		name     string
		deadline bool
	}{
		{name: "deadline", deadline: true},
		{name: "cancellation"},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close() }()
			accepted := make(chan net.Conn, 1)
			go func() {
				conn, err := listener.Accept()
				if err == nil {
					accepted <- conn
				}
			}()
			mailer, err := NewSMTPMailer(SMTPConfig{
				Addr: listener.Addr().String(), From: "sender@example.test", Timeout: 5 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.deadline {
				attemptCtx, stopDeadline := context.WithTimeout(ctx, 200*time.Millisecond)
				defer stopDeadline()
				ctx = attemptCtx
			}
			result := make(chan error, 1)
			go func() { result <- mailer.Send(ctx, "receiver@example.test", "Test", "Synthetic message") }()
			select {
			case conn := <-accepted:
				defer func() { _ = conn.Close() }()
			case <-time.After(time.Second):
				t.Fatal("SMTP dial did not complete")
			}
			if !test.deadline {
				cancel()
			}
			select {
			case err := <-result:
				if err == nil || (!errors.Is(ctx.Err(), context.Canceled) && !test.deadline) {
					t.Fatalf("expected interrupted SMTP exchange, got %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("SMTP ignored the attempt context while reading the greeting")
			}
		})
	}
}
