// Command loadgen sends synthetic MCP events to a Sancho collector, for development and
// demos. It simulates several agents running sessions that call tools in sequence.
//
//	go run ./cmd/loadgen -token sancho_... -endpoint http://localhost:8081 -rate 20 -duration 1m
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	mrand "math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	collectorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1/collectorv1connect"
	mcpv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/mcp/v1"
)

type tool struct {
	name    string
	p50ms   float64
	errRate float64
	next    []string // likely follow-up tools
}

var tools = []tool{
	{"search_issues", 120, 0.02, []string{"get_issue", "search_issues"}},
	{"get_issue", 40, 0.01, []string{"add_comment", "update_issue", "get_issue"}},
	{"add_comment", 90, 0.05, []string{"get_issue"}},
	{"update_issue", 110, 0.08, []string{"get_issue"}},
	{"list_projects", 60, 0.0, []string{"search_issues"}},
	{"export_report", 2500, 0.15, nil},
	{"delete_issue", 80, 0.3, nil}, // rarely used
}

var clients = []struct {
	name, version string
	weight        int
}{
	{"claude-code", "2.3.1", 5},
	{"cursor", "1.9.0", 3},
	{"codex-cli", "0.40.2", 2},
	{"custom-agent", "0.1.0", 1},
}

func main() {
	endpoint := flag.String("endpoint", envOr("SANCHO_ENDPOINT", "http://localhost:8081"), "collector URL")
	token := flag.String("token", os.Getenv("SANCHO_TOKEN"), "ingest token")
	rate := flag.Float64("rate", 10, "events per second")
	duration := flag.Duration("duration", time.Minute, "how long to run (0 = forever)")
	backfill := flag.Duration("backfill", 0, "also send events spread over this much past time (max 7 days)")
	flag.Parse()
	if *token == "" {
		fmt.Fprintln(os.Stderr, "missing -token or SANCHO_TOKEN")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if *duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *duration)
		defer cancel()
	}

	client := collectorv1connect.NewCollectorServiceClient(http.DefaultClient, *endpoint, connect.WithProtoJSON())
	res := &collectorv1.Resource{
		SdkName: "sancho-loadgen", SdkVersion: "0.0.0", SdkLanguage: "go",
		ServerName: "issue-tracker-mcp", ServerVersion: "1.4.0", InstanceId: uuid.NewString(),
		Attributes: map[string]string{"env": "dev"},
	}
	send := func(events []*collectorv1.McpEvent, catalogs []*collectorv1.CatalogSnapshot) error {
		req := connect.NewRequest(&collectorv1.ExportRequest{Resource: res, Events: events, Catalogs: catalogs})
		req.Header().Set("Authorization", "Bearer "+*token)
		resp, err := client.Export(ctx, req)
		if err != nil {
			return err
		}
		if n := len(resp.Msg.GetRejectedEvents()); n > 0 {
			fmt.Fprintf(os.Stderr, "rejected %d events, first: %s\n", n, resp.Msg.GetRejectedEvents()[0].GetReason())
		}
		return nil
	}

	if err := send(nil, []*collectorv1.CatalogSnapshot{catalog()}); err != nil {
		fmt.Fprintln(os.Stderr, "catalog:", err)
		os.Exit(1)
	}

	sim := newSimulator()
	if *backfill > 0 {
		if *backfill > 7*24*time.Hour-time.Hour {
			*backfill = 7*24*time.Hour - time.Hour
		}
		start := time.Now().Add(-*backfill)
		n := int(backfill.Hours() * 600) // ~10/min
		var batch []*collectorv1.McpEvent
		for i := 0; i < n; i++ {
			at := start.Add(time.Duration(float64(*backfill) * float64(i) / float64(n)))
			batch = append(batch, sim.next(at))
			if len(batch) == 1000 {
				if err := send(batch, nil); err != nil {
					fmt.Fprintln(os.Stderr, "backfill:", err)
					os.Exit(1)
				}
				batch = nil
			}
		}
		if len(batch) > 0 {
			if err := send(batch, nil); err != nil {
				fmt.Fprintln(os.Stderr, "backfill:", err)
				os.Exit(1)
			}
		}
		fmt.Printf("backfilled %d events\n", n)
	}

	flush := time.NewTicker(2 * time.Second)
	defer flush.Stop()
	gen := time.NewTicker(time.Duration(float64(time.Second) / *rate))
	defer gen.Stop()
	var batch []*collectorv1.McpEvent
	total := 0
	for {
		select {
		case <-ctx.Done():
			if len(batch) > 0 {
				ctx = context.Background() // the run context is done; flush the tail anyway
				if err := send(batch, nil); err == nil {
					total += len(batch)
				}
			}
			fmt.Printf("sent %d live events\n", total)
			return
		case <-gen.C:
			batch = append(batch, sim.next(time.Now()))
		case <-flush.C:
			if len(batch) == 0 {
				continue
			}
			if err := send(batch, nil); err != nil {
				fmt.Fprintln(os.Stderr, "send:", err)
				continue
			}
			total += len(batch)
			batch = nil
		}
	}
}

func catalog() *collectorv1.CatalogSnapshot {
	c := &collectorv1.CatalogSnapshot{TimeUnixNano: uint64(time.Now().UnixNano()), Hash: "v1"}
	for _, t := range tools {
		c.Tools = append(c.Tools, &collectorv1.CatalogTool{Name: t.name, Description: "Synthetic tool " + t.name, InputSchemaJson: `{"type":"object"}`})
	}
	c.Tools = append(c.Tools, &collectorv1.CatalogTool{Name: "archive_project", Description: "Never called by the simulator"})
	c.Prompts = []*collectorv1.CatalogPrompt{{Name: "triage", Description: "Triage new issues"}}
	c.Resources = []*collectorv1.CatalogResource{{Uri: "issues://{id}", Name: "Issue", IsTemplate: true}}
	return c
}

type session struct {
	key, client, version string
	last                 string
	left                 int
	user, account, plan  string // ADR 0012: as an SDK with hashing would send them
}

// identify gives a session one of ~200 users in ~25 accounts; a few stay anonymous.
func (s *session) identify() *session {
	if mrand.Float64() < 0.1 {
		return s
	}
	acct := mrand.IntN(25)
	s.account = loadgenHash(fmt.Sprintf("acct-%d", acct))
	s.user = loadgenHash(fmt.Sprintf("user-%d-%d", acct, mrand.IntN(8)))
	s.plan = [...]string{"free", "free", "pro", "team"}[acct%4]
	return s
}

func loadgenHash(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])[:32]
}

type simulator struct{ sessions []*session }

func newSimulator() *simulator { return &simulator{} }

func (s *simulator) next(at time.Time) *collectorv1.McpEvent {
	if len(s.sessions) < 8 {
		s.sessions = append(s.sessions, newSession())
	}
	i := mrand.IntN(len(s.sessions))
	sess := s.sessions[i]
	sess.left--
	if sess.left <= 0 {
		s.sessions[i] = newSession()
	}

	method := "tools/call"
	var t tool
	switch r := mrand.Float64(); {
	case r < 0.04:
		method = "tools/list"
	case r < 0.06:
		method = "server/discover"
	case r < 0.08:
		method = "resources/read"
	default:
		t = pickTool(sess.last)
		sess.last = t.name
	}

	e := &collectorv1.McpEvent{
		EventId:           uuid.NewString(),
		StartTimeUnixNano: uint64(at.UnixNano()),
		Method:            method,
		Status:            mcpv1.CallStatus_CALL_STATUS_OK,
		Client:            &mcpv1.ClientInfo{Name: sess.client, Version: sess.version},
		ProtocolVersion:   "2026-07-28",
		Transport:         mcpv1.Transport_TRANSPORT_STREAMABLE_HTTP,
		TraceId:           randHex(16),
		SpanId:            randHex(8),
		SessionKey:        sess.key,
		JsonrpcRequestId:  fmt.Sprint(mrand.IntN(100000)),
		RequestBytes:      uint32(100 + mrand.IntN(800)),
		ResponseBytes:     uint32(200 + mrand.IntN(20000)),
		UserId:            sess.user,
		AccountId:         sess.account,
	}
	if sess.plan != "" {
		e.Traits = map[string]string{"plan": sess.plan}
	}
	if sess.version == "0.1.0" {
		e.ProtocolVersion = "2025-11-25"
	}
	p50 := 15.0
	if method == "tools/call" {
		e.Target = t.name
		p50 = t.p50ms
		if mrand.Float64() < t.errRate {
			e.Status = mcpv1.CallStatus_CALL_STATUS_TOOL_ERROR
			e.ErrorMessage = "upstream API returned 502"
		} else if t.name == "delete_issue" && mrand.Float64() < 0.5 {
			e.Status = mcpv1.CallStatus_CALL_STATUS_INPUT_REQUIRED
		}
	}
	if method == "resources/read" {
		e.Target = "issues://{id}"
	}
	if mrand.Float64() < 0.005 {
		e.Status = mcpv1.CallStatus_CALL_STATUS_PROTOCOL_ERROR
		code := int32(-32602)
		e.ErrorCode = &code
		e.ErrorMessage = "Invalid params"
	}
	// Log-normal-ish latency around p50.
	ms := p50 * (0.5 + mrand.ExpFloat64())
	e.DurationUs = uint64(ms * 1000)
	return e
}

func newSession() *session {
	total := 0
	for _, c := range clients {
		total += c.weight
	}
	r := mrand.IntN(total)
	for _, c := range clients {
		if r < c.weight {
			return (&session{key: uuid.NewString(), client: c.name, version: c.version, left: 3 + mrand.IntN(15)}).identify()
		}
		r -= c.weight
	}
	return &session{key: uuid.NewString(), client: "unknown", left: 5}
}

func pickTool(last string) tool {
	if last != "" && mrand.Float64() < 0.7 {
		for _, t := range tools {
			if t.name == last && len(t.next) > 0 {
				return byName(t.next[mrand.IntN(len(t.next))])
			}
		}
	}
	weights := []int{30, 25, 10, 8, 10, 3, 1}
	total := 0
	for _, w := range weights {
		total += w
	}
	r := mrand.IntN(total)
	for i, w := range weights {
		if r < w {
			return tools[i]
		}
		r -= w
	}
	return tools[0]
}

func byName(n string) tool {
	for _, t := range tools {
		if t.name == n {
			return t
		}
	}
	return tools[0]
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
