package agent

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"ground-control/internal/proto"
)

// The Chrome sidecar shares this container's network namespace, so its sockets show in this container's /proc/net/tcp. The agent
// looks at them every browserEvery while the browser listens, and tells the hub whether it is in use; the hub stops an unused one.

const (
	devtoolsPort = 0x2406 // 9222
	stateEstab   = "01"
	stateListen  = "0A"
)

var browserEvery = 30 * time.Second

// tcpPort reads the text of /proc/net/tcp or /proc/net/tcp6 and counts the sockets whose local port is port, by state ("01" is
// ESTABLISHED, "0A" is LISTEN). Lines that do not parse are skipped.
func tcpPort(table string, port int, state string) int {
	n := 0
	for i, line := range strings.Split(table, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 4 {
			continue // the header, or a short line
		}
		_, p, ok := strings.Cut(f[1], ":")
		if !ok || len(p) != 4 {
			continue
		}
		if strings.EqualFold(p, hex4(port)) && f[3] == state {
			n++
		}
	}
	return n
}

func hex4(n int) string {
	const digits = "0123456789ABCDEF"
	return string([]byte{digits[n>>12&15], digits[n>>8&15], digits[n>>4&15], digits[n&15]})
}

// pagesOpen reads the answer of /json/list: true when there is a page other than about:blank.
func pagesOpen(list []byte) bool {
	var targets []struct{ Type, URL string }
	if err := json.Unmarshal(list, &targets); err != nil {
		return false
	}
	for _, t := range targets {
		if t.Type == "page" && t.URL != "about:blank" {
			return true
		}
	}
	return false
}

// browserTables is what the agent reads: the two files, or a stand-in for a test.
type browserTables func() (tcp4, tcp6 string, err error)

func procTables() (string, string, error) {
	a, err4 := os.ReadFile("/proc/net/tcp")
	b, err6 := os.ReadFile("/proc/net/tcp6")
	if err4 != nil && err6 != nil {
		return "", "", err4
	}
	return string(a), string(b), nil
}

// browserReport looks once. It returns nil when no browser listens. A /proc that cannot be read is reported as Unknown, which is
// taken as in use: nothing is known, so nothing is stopped.
func browserReport(tables browserTables, list func() []byte) *proto.BrowserReport {
	t4, t6, err := tables()
	if err != nil {
		return &proto.BrowserReport{Unknown: true}
	}
	if tcpPort(t4, devtoolsPort, stateListen)+tcpPort(t6, devtoolsPort, stateListen) == 0 {
		return nil
	}
	// The connection counts are read before the page list is asked for: that request is a connection of its own.
	r := &proto.BrowserReport{Connected: tcpPort(t4, devtoolsPort, stateEstab)+tcpPort(t6, devtoolsPort, stateEstab) > 0}
	if data := list(); data != nil {
		r.Pages = pagesOpen(data)
	}
	return r
}

var devtoolsClient = http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

func devtoolsList() []byte {
	res, err := devtoolsClient.Get("http://127.0.0.1:9222/json/list")
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil || res.StatusCode != http.StatusOK {
		return nil
	}
	return data
}

// watchBrowser reports every browserEvery whether the browser is in use, while one listens.
func (a *Agent) watchBrowser(ctx context.Context) {
	warned := false
	tick := time.NewTicker(browserEvery)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
		r := browserReport(procTables, devtoolsList)
		if r != nil && r.Unknown && !warned {
			warned = true
			log.Print("browser: /proc/net/tcp cannot be read: the browser is never stopped for being idle")
		}
		if r != nil {
			a.report(proto.Event{Type: "browser", Browser: r})
		}
	}
}
