package node

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"ouroboros/internal/session"
)

// Timeouts for "ouro status --check"; tests shorten them.
var (
	statusCheckTimeout = 3 * time.Second
	statusListenWait   = 500 * time.Millisecond
	statusWebPoll      = 25 * time.Millisecond
)

func (c *nodeCommands) status(ctx context.Context, args []string) error {
	check := false
	for _, arg := range args {
		if arg != "--check" {
			return fmt.Errorf("unknown flag %q", arg)
		}
		check = true
	}
	s, err := c.local.Status()
	if err != nil {
		return err
	}
	if !s.Running {
		if check {
			return session.ErrNotRunning
		}
		fmt.Fprintln(c.term.Out, "○ not running")
		return nil
	}
	if check {
		if err := c.checkReachable(ctx, s.WebPort); err != nil {
			return err
		}
	}
	fmt.Fprintf(c.term.Out, "● running  id=%s  name=%s  port=%d  model=%s\n",
		s.ID, s.Name, s.Port, cmp.Or(s.Model, "(setup)"))
	return nil
}

func (c *nodeCommands) checkReachable(ctx context.Context, webPort int) error {
	checkCtx, cancel := context.WithTimeout(ctx, statusCheckTimeout)
	defer cancel()
	client := session.NewClient(c.local.Home)
	client.Listening = statusListenWait
	if _, err := client.Instance(checkCtx); err != nil {
		return fmt.Errorf("local node is not responding: %w", err)
	}
	if webPort <= 0 {
		return nil
	}
	return checkWebLogin(checkCtx, webPort)
}

func checkWebLogin(ctx context.Context, port int) error {
	url := fmt.Sprintf("http://127.0.0.1:%d/login", port)
	httpClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	deadline := time.Now().Add(statusListenWait)
	var lastErr error
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := httpClient.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("web UI on port %d is not responding: %w", port, cmp.Or(lastErr, errors.New("timed out")))
		}
		time.Sleep(statusWebPoll)
	}
}
