package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"olx-mcp/internal/olx"
	"olx-mcp/internal/store"
)

type fakeAd struct {
	id      int
	price   int
	created string // RFC3339; empty = long ago
}

// fakeOLX is a mutable stand-in for OLX: newest ad first.
type fakeOLX struct {
	mu      sync.Mutex
	ads     []fakeAd
	block   atomic.Bool
	hits    atomic.Int32
	hitsURL atomic.Int32
}

func offerJSON(a fakeAd) string {
	return fmt.Sprintf(`{"id":%d,"title":"Laptop %d | pro","url":"https://www.olx.ua/d/uk/obyavlenie/laptop-%d.html",
"created_time":%q,"last_refresh_time":"2026-12-18T10:00:00+02:00",
"description":"Great<br />laptop &amp; charger",
"params":[{"key":"price","name":"Ціна","value":{"value":%d,"currency":"UAH","label":"%d грн."}},
{"key":"state","name":"Стан","value":{"key":"used","label":"Вживане"}}],
"location":{"city":{"name":"Київ"},"district":{"name":"Печерськ"}},
"photos":[{"link":"https://img/a;s={width}x{height}"},{"link":"https://img/b;s={width}x{height}"}]}`,
		a.id, a.id, a.id, createdOf(a), a.price, a.price)
}

func createdOf(a fakeAd) string {
	if a.created != "" {
		return a.created
	}
	return "2026-12-01T10:00:00+02:00"
}

func (f *fakeOLX) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.hits.Add(1)
	if f.block.Load() {
		w.WriteHeader(403)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/api/v1/offers":
		var items []string
		for _, a := range f.ads {
			items = append(items, offerJSON(a))
		}
		fmt.Fprintf(w, `{"data":[%s],"metadata":{"visible_total_count":%d,"source":{"promoted":[]}}}`,
			strings.Join(items, ","), len(f.ads))
	case strings.HasPrefix(r.URL.Path, "/api/v1/offers/"):
		id, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/api/v1/offers/"))
		for _, a := range f.ads {
			if a.id == id {
				fmt.Fprintf(w, `{"data":%s}`, offerJSON(a))
				return
			}
		}
		w.WriteHeader(404)
	default: // HTML ad page, for URL resolution
		f.hitsURL.Add(1)
		fmt.Fprint(w, `<div data-cy="ad-footer-bar-section">ID: 2</div>`)
	}
}

type env struct {
	t    *testing.T
	fake *fakeOLX
	cs   *mcp.ClientSession
	url  string
}

func setup(t *testing.T) *env {
	t.Helper()
	fake := &fakeOLX{ads: []fakeAd{{id: 3, price: 3000}, {id: 2, price: 2000}, {id: 1, price: 1000}}}
	hs := httptest.NewServer(fake)
	t.Cleanup(hs.Close)

	cfg := olx.DefaultConfig()
	cfg.BaseURL, cfg.RateInterval, cfg.Jitter, cfg.RetryBase = hs.URL, time.Millisecond, 0, time.Millisecond
	client := olx.New(cfg)

	var (
		once sync.Once
		st   *store.Store
	)
	open := func() (*store.Store, error) {
		var err error
		once.Do(func() { st, err = store.Open(filepath.Join(t.TempDir(), "s.sqlite3")) })
		return st, err
	}
	srv := New(client, open, "test")
	ctx := context.Background()
	t1, t2 := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close(); _ = ss.Wait() })
	return &env{t: t, fake: fake, cs: cs, url: hs.URL}
}

// call returns the tool's text and whether it was an error result.
func (e *env) call(name string, args map[string]any) (string, bool) {
	e.t.Helper()
	res, err := e.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		e.t.Fatalf("%s: protocol error %v", name, err)
	}
	if res.StructuredContent != nil {
		e.t.Errorf("%s returned StructuredContent; that duplicates the text payload", name)
	}
	var b strings.Builder
	for _, c := range res.Content {
		b.WriteString(c.(*mcp.TextContent).Text)
	}
	return b.String(), res.IsError
}

func TestToolsAreListedWithTightSchemas(t *testing.T) {
	e := setup(t)
	list, err := e.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*mcp.Tool{}
	total := 0
	for _, tool := range list.Tools {
		got[tool.Name] = tool
		raw, _ := json.Marshal(tool)
		total += len(raw)
		if tool.OutputSchema != nil {
			t.Errorf("%s declares an output schema; text output must not", tool.Name)
		}
	}
	for _, name := range []string{"olx_categories", "olx_search", "olx_ad", "olx_watch_add", "olx_watch_check", "olx_watch_list", "olx_watch_remove"} {
		if got[name] == nil {
			t.Errorf("missing tool %s", name)
		}
	}
	raw, _ := json.Marshal(got["olx_search"].InputSchema)
	for _, want := range []string{`"enum":["relevance","newest","price_asc","price_desc"]`, `"maximum":100`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("search schema lacks %s: %s", want, raw)
		}
	}
	// the tool list is paid for on every session; keep it small
	if total > 9000 {
		t.Errorf("tool definitions total %d bytes; trim descriptions", total)
	}
	t.Logf("tool list payload: %d bytes", total)
}

func TestSearchOutputIsCompactLines(t *testing.T) {
	e := setup(t)
	out, isErr := e.call("olx_search", map[string]any{"query": "laptop", "limit": 2})
	if isErr {
		t.Fatal(out)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 4 { // header + 2 ads + "more:"
		t.Fatalf("lines=%d:\n%s", len(lines), out)
	}
	if !strings.HasPrefix(lines[0], "1-2 of ~3 for «laptop»") {
		t.Errorf("header: %q", lines[0])
	}
	cols := strings.Split(lines[1], " | ")
	if len(cols) != 7 || cols[0] != "3" || cols[1] != "3000 грн." || cols[2] != "Laptop 3 / pro" || cols[3] != "Київ, Печерськ" || cols[5] != "вживане" {
		t.Errorf("ad line: %q (cols=%d)", lines[1], len(cols))
	}
	if lines[3] != "more: offset=2" {
		t.Errorf("paging hint: %q", lines[3])
	}
	if strings.Contains(out, `{"`) || strings.Contains(out, "photos") {
		t.Errorf("output leaked JSON/photos:\n%s", out)
	}
}

func TestSearchValidationErrorsReachTheModel(t *testing.T) {
	e := setup(t)
	// schema violations come back as a tool error naming the valid values, so the model can self-correct
	out, isErr := e.call("olx_search", map[string]any{"sort": "created_time:desc"})
	if !isErr || !strings.Contains(out, "price_asc") {
		t.Errorf("invalid sort: isErr=%v out=%q", isErr, out)
	}
	out, isErr = e.call("olx_search", map[string]any{"price_from": 10, "price_to": 5})
	if !isErr || !strings.Contains(out, "price_from") {
		t.Errorf("isErr=%v out=%q", isErr, out)
	}
}

func TestAdDetailByIDAndURL(t *testing.T) {
	e := setup(t)
	out, isErr := e.call("olx_ad", map[string]any{"id_or_url": "3", "photos": 1})
	if isErr {
		t.Fatal(out)
	}
	for _, want := range []string{"3 | Laptop 3 / pro", "price: 3000 грн.", "Great\nlaptop & charger", "photos (1 of 2): https://img/a;s=800x600"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "<br") || strings.Contains(out, "img/b") {
		t.Errorf("html or extra photo leaked:\n%s", out)
	}
	// a URL resolves through the ad page footer (fake returns id 2)
	out, isErr = e.call("olx_ad", map[string]any{"id_or_url": e.url + "/d/uk/obyavlenie/x-ID1abc.html"})
	if isErr || !strings.HasPrefix(out, "2 | Laptop 2") {
		t.Errorf("isErr=%v out=%q", isErr, out)
	}
	out, isErr = e.call("olx_ad", map[string]any{"id_or_url": "999"})
	if !isErr || !strings.Contains(out, "not found") {
		t.Errorf("isErr=%v out=%q", isErr, out)
	}
	out, isErr = e.call("olx_ad", map[string]any{"id_or_url": "https://evil.example/x"})
	if !isErr || !strings.Contains(out, "olx.ua") {
		t.Errorf("isErr=%v out=%q", isErr, out)
	}
}

func TestCategoriesNeedNoNetwork(t *testing.T) {
	e := setup(t)
	before := e.fake.hits.Load()
	out, isErr := e.call("olx_categories", nil)
	if isErr || !strings.Contains(out, "1532 | Авто") || e.fake.hits.Load() != before {
		t.Fatalf("isErr=%v hits %d->%d\n%s", isErr, before, e.fake.hits.Load(), out)
	}
}

func TestWatchLifecycle(t *testing.T) {
	e := setup(t)
	out, isErr := e.call("olx_watch_add", map[string]any{"name": "lap", "query": "laptop", "price_to": 5000})
	if isErr || !strings.Contains(out, `watch "lap" saved`) {
		t.Fatalf("add: %v %q", isErr, out)
	}
	if _, isErr := e.call("olx_watch_add", map[string]any{"name": "x"}); !isErr {
		t.Error("a watch without any filter must be rejected")
	}

	out, _ = e.call("olx_watch_check", map[string]any{"name": "lap"})
	if !strings.Contains(out, "baseline recorded, 3 ads") {
		t.Fatalf("baseline: %q", out)
	}
	out, _ = e.call("olx_watch_check", map[string]any{"name": "lap"})
	if !strings.Contains(out, "nothing new") {
		t.Fatalf("second check: %q", out)
	}

	// ad 4 is posted after the last check; ad 5 was posted long ago but only now enters the window
	// (bumped); ad 2 gets cheaper
	e.fake.mu.Lock()
	e.fake.ads = []fakeAd{
		{id: 4, price: 4000, created: "2999-01-01T00:00:00Z"}, {id: 5, price: 5000},
		{id: 3, price: 3000}, {id: 2, price: 1500}, {id: 1, price: 1000}}
	e.fake.mu.Unlock()
	out, _ = e.call("olx_watch_check", map[string]any{"name": "lap"})
	for _, want := range []string{"1 new, 1 older, 1 price drops", "NEW  4 | 4000 грн.", "OLD  5 | 5000 грн.", "DROP 2 | 2000 -> 1500"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	out, _ = e.call("olx_watch_check", map[string]any{"name": "lap"})
	if !strings.Contains(out, "nothing new") {
		t.Errorf("changes must be reported once: %q", out)
	}

	out, _ = e.call("olx_watch_list", nil)
	if !strings.Contains(out, `lap | query="laptop" to=5000 |`) {
		t.Errorf("list: %q", out)
	}
	if out, _ = e.call("olx_watch_remove", map[string]any{"name": "lap"}); !strings.Contains(out, "removed") {
		t.Errorf("remove: %q", out)
	}
	if out, isErr = e.call("olx_watch_check", map[string]any{"name": "lap"}); !isErr || !strings.Contains(out, "no such watch") {
		t.Errorf("checking a removed watch: %v %q", isErr, out)
	}
}

func TestWatchCheckDoesNotRecordStaleData(t *testing.T) {
	e := setup(t)
	e.call("olx_watch_add", map[string]any{"name": "w", "query": "laptop"})
	e.call("olx_watch_check", map[string]any{"name": "w"}) // baseline

	e.fake.block.Store(true)
	out, isErr := e.call("olx_watch_check", map[string]any{"name": "w"})
	if !isErr || !strings.Contains(out, "refusing") {
		t.Fatalf("a blocked watch check must fail loudly: %v %q", isErr, out)
	}
	list, _ := e.call("olx_watch_list", nil)
	if strings.Contains(list, "never") {
		t.Errorf("baseline lost: %q", list)
	}
}

func TestBlockedIsActionableAndStopsTraffic(t *testing.T) {
	e := setup(t)
	e.fake.block.Store(true)
	out, isErr := e.call("olx_search", map[string]any{"query": "fresh"})
	if !isErr || !strings.Contains(out, "No requests will be sent for") || !strings.Contains(out, "403") {
		t.Fatalf("%v %q", isErr, out)
	}
	hits := e.fake.hits.Load()
	for i := 0; i < 3; i++ {
		e.call("olx_search", map[string]any{"query": fmt.Sprint("q", i)})
		e.call("olx_ad", map[string]any{"id_or_url": "3"})
	}
	if e.fake.hits.Load() != hits {
		t.Fatalf("%d requests leaked through an open circuit", e.fake.hits.Load()-hits)
	}
}
