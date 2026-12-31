package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"golang.org/x/sys/unix"
)

var errNoPresence = errors.New("connection service is not running")

func presenceSocket(profilePath string) (string, error) {
	path, err := filepath.Abs(profilePath)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(path))
	return filepath.Join(filepath.Dir(path), ".presence-"+hex.EncodeToString(hash[:6])+".sock"), nil
}

func startPresence(ctx context.Context, profilePath, endpointID string) error {
	status, err := controlPresence(ctx, profilePath, "status")
	if err == nil {
		id, _, _ := strings.Cut(status, " ")
		if id != endpointID {
			return errors.New("another device is connected from this profile. Run `notily logout` before signing in again")
		}
		return nil
	}
	if !errors.Is(err, errNoPresence) {
		return err
	}

	executable, err := os.Executable()
	if err != nil {
		return err
	}
	command := exec.Command(executable, "__presence", profilePath)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	output, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	if err := command.Start(); err != nil {
		return err
	}

	started := make(chan string, 1)
	go func() {
		reply, _ := bufio.NewReader(output).ReadString('\n')
		started <- strings.TrimSpace(reply)
	}()
	wait, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	select {
	case <-wait.Done():
		_ = command.Process.Kill()
		_ = command.Wait()
		return fmt.Errorf("connect device: %w", wait.Err())
	case reply := <-started:
		if reply != endpointID {
			_ = command.Process.Kill()
			_ = command.Wait()
			if reason, found := strings.CutPrefix(reply, "error: "); found {
				return errors.New(reason)
			}
			return errors.New("connection service did not start")
		}
	}
	_ = output.Close()
	_ = command.Process.Release()
	return nil
}

func stopPresence(ctx context.Context, profilePath string) error {
	if _, err := controlPresence(ctx, profilePath, "offline"); err != nil {
		if errors.Is(err, errNoPresence) {
			return nil
		}
		return err
	}
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-wait.Done():
			return fmt.Errorf("disconnect device: %w", wait.Err())
		case <-ticker.C:
			if _, err := controlPresence(wait, profilePath, "status"); errors.Is(err, errNoPresence) {
				return nil
			}
		}
	}
}

func controlPresence(ctx context.Context, profilePath, action string) (string, error) {
	path, err := presenceSocket(profilePath)
	if err != nil {
		return "", err
	}
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return "", errNoPresence
	}
	if err != nil {
		return "", fmt.Errorf("contact connection service: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		return "", err
	}
	if _, err := fmt.Fprintln(conn, action); err != nil {
		return "", err
	}
	response, err := bufio.NewReaderSize(conn, 256).ReadSlice('\n')
	if err != nil {
		return "", fmt.Errorf("read connection status: %w", err)
	}
	return strings.TrimSpace(string(response)), nil
}

func runPresence(ctx context.Context, profilePath string, reportReady bool) (runErr error) {
	client, err := loadProfile(profilePath)
	if err != nil {
		return err
	}
	path, err := presenceSocket(profilePath)
	if err != nil {
		return err
	}

	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return errors.New("a connection service is already starting or running")
	}
	health := newLocalHealth(profilePath, client)
	serviceCtx := ctx
	defer func() {
		if runErr == nil || serviceCtx.Err() != nil {
			health.update(healthStopped, "Stopped", "")
			return
		}
		var fault receiverFault
		if errors.As(runErr, &fault) {
			if errors.Is(runErr, errUnauthorized) {
				health.update(healthAuthRequired, "Stopped", fault.code)
			} else {
				health.update(healthFailed, "Stopped", fault.code)
			}
			return
		}
		health.update(healthFailed, "Stopped", "storage_failed")
	}()
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return errors.New("connection control path is not a socket")
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	inbox, err := os.OpenFile(inboxPath(profilePath, client.ID), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open local inbox: %w", err)
	}
	defer inbox.Close()
	if err := inbox.Chmod(0o600); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	events := newLiveHookQueue()
	done := make(chan struct{})
	hook := messageHook{configPath: hookConfigPath(profilePath), health: health}
	health.update("", "Available", "")
	go func() { defer close(done); runDiagnosedHookWorker(ctx, inbox, &hook, events.events, health) }()
	defer func() {
		cancel()
		<-done
	}()
	var receiving atomic.Bool
	go servePresenceControl(listener, client.ID, &receiving, cancel)
	if reportReady {
		if _, err := fmt.Fprintln(os.Stdout, client.ID); err != nil {
			return err
		}
		_ = os.Stdout.Close()
	}

	delay := time.Second
	for {
		connected, err := receiveMessages(ctx, client, profilePath, inbox, &receiving, events, health)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var fault receiverFault
			if !errors.As(err, &fault) || fault.terminal {
				return err
			}
			health.update(healthReconnecting, "", fault.code)
		} else if ctx.Err() == nil {
			health.update(healthReconnecting, "", "connection_lost")
		}
		if connected {
			delay = time.Second
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
			delay = min(delay*2, 30*time.Second)
		}
	}
}

func receiveMessages(ctx context.Context, client profile, profilePath string, inbox *os.File, receiving *atomic.Bool, events *liveHookQueue, health *localHealth) (connected bool, err error) {
	p, _, err := registerE2EE(ctx, client, profilePath)
	if err != nil {
		return false, registrationFault(ctx, err)
	}
	device, err := openReadyPresence(ctx, client, "device")
	if err != nil {
		return false, presenceFault(err)
	}
	defer device.CloseNow()
	ctx = device.CloseRead(ctx)

	workspace, err := openReadyPresence(ctx, client, "presence")
	if err != nil {
		return false, presenceFault(err)
	}
	defer workspace.CloseNow()
	receiving.Store(true)
	health.update(healthReceiving, "", "")
	defer receiving.Store(false)
	// Only queued events are scoped to the connection. A command that has
	// started can finish independently of a transient network disconnect.
	liveCtx, disconnect := context.WithCancel(ctx)
	defer func() {
		disconnect()
		events.discardWaiting()
	}()
	go clearDeletedHistoryWithHealth(liveCtx, client, profilePath, health)
	err = receiveWorkspaceMessages(liveCtx, workspace, inbox, client, profilePath, p, events, health)
	return true, err
}

func openReadyPresence(ctx context.Context, client profile, mode string) (*websocket.Conn, error) {
	conn, err := openStream(ctx, client, mode)
	if err != nil {
		return nil, err
	}
	wait, finish := context.WithTimeout(ctx, 5*time.Second)
	defer finish()
	var ready frame
	if err := wsjson.Read(wait, conn, &ready); err != nil {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("wait for server to confirm presence: %w", err)
	}
	if ready.Type != "ready" {
		_ = conn.CloseNow()
		return nil, errors.New("server did not confirm presence")
	}
	return conn, nil
}

func receiveWorkspaceMessages(ctx context.Context, conn *websocket.Conn, inbox *os.File, client profile, profilePath string, p e2eePrivate, events *liveHookQueue, health *localHealth) error {
	for {
		var message frame
		if err := wsjson.Read(ctx, conn, &message); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var syntax *json.SyntaxError
			var kind *json.UnmarshalTypeError
			if errors.As(err, &syntax) || errors.As(err, &kind) {
				return receiverFault{"invalid_frame", false, err}
			}
			return receiverFault{"connection_lost", false, err}
		}
		if message.Type != "message" {
			continue
		}
		event := receivedEvent{
			Type: "message.received", ID: message.ID,
			From: message.From, To: message.To, Text: message.Text, Title: message.Title, Content: message.Content, ReceivedAt: time.Now().UTC(),
			WorkspaceID: message.WorkspaceID, WorkspaceName: message.WorkspaceName, FromName: message.FromName,
			FromEndpoint: message.FromEndpoint, ToEndpoint: message.ToEndpoint, Topics: message.Topics,
			CreatedAt: message.CreatedAt, CorrelationID: message.CorrelationID, ReplyTo: message.ReplyTo,
		}
		if err := authenticateEvent(ctx, client, profilePath, p, message, &event); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			health.update("", "", rejectedMessageReason(err))
			continue
		}
		ack := frame{Type: "ack", ID: message.ID, To: message.From}
		unlock, err := lockInbox(inbox.Name())
		if err != nil {
			return receiverFault{"storage_failed", true, fmt.Errorf("lock local inbox: %w", err)}
		}
		if event.Attachment == nil {
			event.Attachment = message.Attachment
		}
		if event.Attachment != nil && event.Attachment.URL != "" {
			if link, err := messageAttachmentLink(client.Server, event.Attachment.URL); err == nil {
				event.Attachment.URL = link.String()
			} else {
				event.Attachment.URL = ""
				health.update("", "", "attachment_invalid")
			}
		}
		generation, err := inboxGeneration(inbox.Name())
		first := false
		if err == nil {
			first, err = recordAuthenticatedEvent(inbox, event)
		}
		unlock()
		if err != nil {
			return receiverFault{"storage_failed", true, fmt.Errorf("save local inbox: %w", err)}
		}
		if err := write(ctx, conn, ack); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return receiverFault{"ack_unconfirmed", false, err}
		}
		if ctx.Err() != nil {
			return nil
		}
		if !first {
			continue
		}
		if !health.hookAvailable() {
			continue
		}
		if !events.offer(liveHookEvent{event: event, generation: generation, disconnected: ctx.Done()}) {
			// Never let a slow command delay receipt of the next message.
			health.update("", "", "hook_queue_full")
			if err := recordLiveHookResult(inbox, generation, hookResult{
				Type: "hook.failed", ID: event.ID, From: event.From, Error: "hook queue full", HandledAt: time.Now().UTC(),
			}); err != nil {
				health.update("", "", "storage_failed")
			}
		}
	}
}

func servePresenceControl(listener *net.UnixListener, endpointID string, receiving *atomic.Bool, cancel context.CancelFunc) {
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			return
		}
		if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
			_ = conn.Close()
			continue
		}
		action, err := bufio.NewReaderSize(conn, 128).ReadSlice('\n')
		if err == nil {
			switch string(action) {
			case "status\n":
				if receiving.Load() {
					_, _ = fmt.Fprintln(conn, endpointID)
				} else {
					_, _ = fmt.Fprintln(conn, endpointID, "unavailable")
				}
			case "offline\n":
				_, _ = fmt.Fprintln(conn, "ok")
				_ = conn.Close()
				cancel()
				return
			}
		}
		_ = conn.Close()
	}
}

func runDiagnosedHookWorker(ctx context.Context, inbox *os.File, hook *messageHook, events <-chan liveHookEvent, health *localHealth) {
	err := hook.run(ctx, inbox, events)
	if ctx.Err() != nil {
		return
	}
	if err == nil {
		health.update("", "Stopped", "")
		return
	}
	health.update("", "Failed", "hook_worker_failed")
	unlock, lockErr := lockInbox(inbox.Name())
	if lockErr != nil {
		health.update("", "", "storage_failed")
		return
	}
	defer unlock()
	if err := recordHookResult(inbox, hookResult{Type: "hook.failed", Error: err.Error(), HandledAt: time.Now().UTC()}); err != nil {
		health.update("", "", "storage_failed")
	}
}
