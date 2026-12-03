package jobengine

import (
	"context"
	"fmt"
	"io"
	"net"
	"time"
)

const (
	// defaultAppPort mirrors siteVhostConfig: when a job carries no port, the
	// vhost proxies to 3000, so that is the port the app must use.
	defaultAppPort = 3000
)

// Verification timing is tunable so tests do not wait for the real window.
var (
	deployVerifyTimeout  = 20 * time.Second
	deployVerifyInterval = 500 * time.Millisecond
	deployDialTimeout    = 1500 * time.Millisecond
)

// deployAppPort reports the port the deploy must serve on and whether the app
// check applies at all. Static sites are served by nginx and have no process
// to verify.
func deployAppPort(params map[string]any) (int, bool) {
	if static, _ := params["static"].(bool); static {
		return 0, false
	}
	switch port := params["port"].(type) {
	case float64:
		if port > 0 {
			return int(port), true
		}
	case int:
		if port > 0 {
			return port, true
		}
	}
	return defaultAppPort, true
}

// verifyDeployedApp fails the deploy when the script exited 0 but nothing is
// listening on the site's port. This is the difference between "the command
// succeeded" and "the site is up": pm2 start reports success even when the app
// crashes on boot, and a syntax error can leave the site down with a green
// deploy.
func verifyDeployedApp(ctx context.Context, params map[string]any, out io.Writer) error {
	port, needed := deployAppPort(params)
	if !needed {
		return nil
	}
	return verifySiteAppRunning(ctx, port, out)
}

// verifySiteAppRunning waits up to deployVerifyTimeout for something to accept
// connections on 127.0.0.1:port. It polls because process managers start the
// app asynchronously, and a healthy app can take a few seconds to bind.
func verifySiteAppRunning(ctx context.Context, port int, out io.Writer) error {
	deadline := time.Now().Add(deployVerifyTimeout)
	fmt.Fprintf(out, "[verify] waiting for the app on port %d (up to %s)...\n", port, deployVerifyTimeout)

	for {
		if err := dialAppPort(port); err == nil {
			fmt.Fprintf(out, "[verify] port %d is accepting connections\n", port)
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf(
				"no process is listening on port %d after %s; the deploy script exited 0 but the app is not serving. Check the process manager output above (pm2 status, pm2 logs) and make sure the app binds the PORT environment variable",
				port, deployVerifyTimeout,
			)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("verification cancelled: %w", ctx.Err())
		case <-time.After(deployVerifyInterval):
		}
	}
}

// dialAppPort attempts a short TCP connection to the app port. nginx proxies
// to 127.0.0.1, so that is the address that matters, not whether the app also
// answers on another interface.
func dialAppPort(port int) error {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), deployDialTimeout)
	if err != nil {
		return err
	}
	return conn.Close()
}
