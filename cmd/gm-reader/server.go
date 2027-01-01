package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/access"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/entrance"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/health"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/lock"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/logx"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/mcpserver"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/paths"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/secure"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/session"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/store"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/syncer"
)

type serverOptions struct {
	host, private, public string
	chats, history        int
	debug                 bool
}

const (
	healthURLEnv = "GM_READER_HEALTH_URL"
	fromEnv      = "GM_READER_PUBLIC_FROM"
)

// runServer is the always-on server that several agents share.
func runServer(ctx context.Context, o serverOptions) error {
	if !secure.Encrypted() {
		if _, err := secure.Seal(nil); err != nil {
			return err
		}
		return errors.New("the server needs GM_READER_KEY, so the pairing is saved encrypted (make one with: openssl rand -base64 32)")
	}
	if o.public != "" && o.host == "" {
		return errors.New("the public entrance needs --host")
	}
	from, err := publicFrom(os.Getenv(fromEnv))
	if err != nil {
		return err
	}
	healthURL := strings.TrimSpace(os.Getenv(healthURLEnv))
	if healthURL != "" {
		if err := health.Validate(healthURL); err != nil {
			return err
		}
	}
	lockPath, err := paths.LockFile()
	if err != nil {
		return err
	}
	unlock, err := lock.Take(lockPath)
	if err != nil {
		return err
	}
	defer unlock()

	log, libgmLog, closer, err := logx.Open(o.debug)
	if err != nil {
		return fmt.Errorf("cannot open log file: %w", err)
	}
	defer closer.Close()
	log.Info().Str("version", version).Bool("public_entrance", o.public != "").Msg("Starting shared server")

	privateFiles()
	accessPath, err := paths.AccessFile()
	if err != nil {
		return err
	}
	acc, err := access.Open(accessPath)
	if err != nil {
		return err
	}
	defer acc.Close()
	acc.TextKey = secure.Subkey("action log text ID")
	dbPath, err := paths.DatabaseFile()
	if err != nil {
		return err
	}
	privateFiles(dbPath, dbPath+"-wal", dbPath+"-shm")
	db, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	sess, err := session.Open()
	if err != nil {
		return err
	}
	sy := syncer.New(log, libgmLog, sess, db, syncer.Options{
		Conversations: o.chats, History: o.history, Server: true, RetryLost: time.Hour,
		OnMessage: func(conv, id string, at time.Time) {
			if err := acc.AddEvent(conv, id, at); err != nil {
				log.Warn().Err(err).Msg("Could not record a new-message event")
			}
		},
	})
	if err := sy.Load(); errors.Is(err, session.ErrNotPaired) {
		log.Warn().Msg("Not paired yet")
	} else if err != nil {
		log.Error().Err(err).Msg("Could not load session")
	}
	if at := sy.PairedAt(); !at.IsZero() {
		if err := acc.NewPairing(at.UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	return serveAgents(ctx, o, sy, sy.Run, sy.Problem, acc, from, healthURL, log)
}

// serveAgents runs the entrances around a backend until ctx ends.
func serveAgents(ctx context.Context, o serverOptions, b mcpserver.Backend, run func(context.Context), problem func() string,
	acc *access.DB, from []netip.Prefix, healthURL string, log zerolog.Logger) error {
	approver, err := mcpserver.NewApprover()
	if err != nil {
		return err
	}
	approver.OnExpired = func(token, tool, conv string) {
		if err := acc.Log(access.Entry{Token: token, Tool: tool, ConversationID: conv, Result: "unanswered", Answer: "none"}); err != nil {
			log.Warn().Err(err).Msg("Could not write the action log")
		}
	}
	cfg := mcpserver.Config{Backend: b, Version: version, Approver: approver, Access: acc, Schemas: mcp.NewSchemaCache()}
	newServer := func(t access.Token) *mcp.Server { return mcpserver.New(cfg, mcpserver.Caller{Token: &t}) }

	priv, err := net.Listen("tcp", o.private)
	if err != nil {
		return err
	}
	defer priv.Close()
	var pub net.Listener
	if o.public != "" {
		if pub, err = net.Listen("tcp", o.public); err != nil {
			return err
		}
		defer pub.Close()
	}
	_, port, _ := net.SplitHostPort(priv.Addr().String())

	// The phone connection stops only after the last request has finished.
	phoneCtx, stopPhone := context.WithCancel(context.WithoutCancel(ctx))
	defer stopPhone()
	webCtx, stopWeb := context.WithCancel(ctx)
	defer stopWeb()
	var phone, web sync.WaitGroup
	phone.Go(func() { run(phoneCtx) })
	go approver.Run(webCtx)
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			if err := acc.Prune(); err != nil {
				log.Warn().Err(err).Msg("Could not remove old log entries")
			}
			select {
			case <-webCtx.Done():
				return
			case <-t.C:
			}
		}
	}()
	var wrongKeys atomic.Int64
	if healthURL != "" {
		m := &health.Monitor{URL: healthURL, Problem: problem, Access: acc, WrongKeys: &wrongKeys, Log: log}
		go m.Run(webCtx)
	}

	errs := make(chan error, 2)
	c := entrance.Config{Access: acc, Server: newServer, Log: log, WrongKeys: &wrongKeys,
		Hosts:   []string{"127.0.0.1:" + port, "localhost:" + port},
		Origins: []string{"http://127.0.0.1:" + port, "http://localhost:" + port}}
	if o.host != "" {
		h := strings.ToLower(o.host) + ":" + port
		c.Hosts, c.Origins = append(c.Hosts, h), append(c.Origins, "https://"+h)
	}
	web.Go(func() { errs <- entrance.Serve(webCtx, priv, c) })
	if pub != nil {
		h := strings.ToLower(o.host)
		pc := c
		pc.Public, pc.From = true, from
		pc.Hosts, pc.Origins = []string{h, h + ":443"}, []string{"https://" + h, "https://claude.ai", "https://claude.com"}
		web.Go(func() { errs <- entrance.Serve(webCtx, pub, pc) })
	}
	fmt.Fprintf(os.Stderr, "gm-reader %s: private entrance on %s, public entrance %s\n", version, priv.Addr(), map[bool]string{true: "ON", false: "off"}[pub != nil])

	err = <-errs // an entrance stopped: normally because ctx ended
	stopWeb()
	web.Wait()
	stopPhone()
	phone.Wait()
	log.Info().Err(err).Msg("Shared server stopped")
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// publicFrom reads the addresses the public entrance accepts.
func publicFrom(s string) ([]netip.Prefix, error) {
	if strings.TrimSpace(s) == "" {
		return entrance.AnthropicRanges, nil
	}
	var out []netip.Prefix
	for _, x := range strings.Split(s, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(x))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", fromEnv, err)
		}
		if p.Bits() < 8 {
			return nil, fmt.Errorf("%s: %s is far too wide", fromEnv, p)
		}
		out = append(out, p)
	}
	return out, nil
}
