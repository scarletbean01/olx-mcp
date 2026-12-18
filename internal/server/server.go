// Package server wires the OLX client and the watch store into MCP tools.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"olx-mcp/internal/olx"
	"olx-mcp/internal/store"
)

const instructions = `OLX.ua marketplace (Ukraine), prices in UAH. Ads are returned as text lines: ` +
	`id | price | title | place | date | flags | url. ` +
	`Use olx_categories for category ids, olx_search to find ads, olx_ad for one ad's detail, ` +
	`and watches to monitor new ads and price drops. Requests are rate-limited and cached. ` +
	`If a result says OLX is refusing requests, do not retry; wait for the stated time.`

// Server holds the tool dependencies.
type Server struct {
	olx       *olx.Client
	openStore func() (*store.Store, error)
	now       func() time.Time
	// checkSem serialises watch checks within this process. Overlapping checks
	// would sample OLX at different moments and could commit out of order; the
	// store's revision token guards across processes, this avoids the pointless
	// "changed while checking" refusals within one. A channel, so a waiting call
	// can give up when its context ends.
	checkSem chan struct{}
}

// New builds the MCP server. openStore is called lazily, on the first watch tool,
// so plain searches never touch SQLite.
func New(c *olx.Client, openStore func() (*store.Store, error), version string) *mcp.Server {
	s := &Server{olx: c, openStore: openStore, now: time.Now, checkSem: make(chan struct{}, 1)}
	srv := mcp.NewServer(&mcp.Implementation{Name: "olx", Title: "OLX.ua", Version: version},
		&mcp.ServerOptions{Instructions: instructions})
	s.register(srv)
	return srv
}

// ---- helpers ---------------------------------------------------------------

func text(s string) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.TrimRight(s, "\n")}}}, nil, nil
}

var (
	yes = true
	no  = false
)

func readOnly(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &yes}
}

// schemaFor infers the input schema from T and lets tweak add what struct tags
// cannot express (enums, numeric bounds).
func schemaFor[T any](tweak func(props map[string]*jsonschema.Schema)) *jsonschema.Schema {
	sc, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err)
	}
	if tweak != nil {
		tweak(sc.Properties)
	}
	return sc
}

func bounds(p *jsonschema.Schema, lo, hi float64) {
	p.Minimum, p.Maximum = &lo, &hi
}

// ---- tool inputs -------------------------------------------------------------

type categoriesIn struct {
	Refresh bool `json:"refresh,omitempty" jsonschema:"always fetch the live category menu (1 request)"`
}

type searchIn struct {
	Query      string  `json:"query,omitempty" jsonschema:"free-text search, e.g. 'macbook pro m1'"`
	CategoryID int     `json:"category_id,omitempty" jsonschema:"numeric category id from olx_categories"`
	CityID     int     `json:"city_id,omitempty" jsonschema:"numeric city id (Київ=268)"`
	PriceFrom  float64 `json:"price_from,omitempty" jsonschema:"minimum price in UAH"`
	PriceTo    float64 `json:"price_to,omitempty" jsonschema:"maximum price in UAH"`
	Sort       string  `json:"sort,omitempty" jsonschema:"relevance (default), newest (recently posted or bumped), price_asc (free/exchange ads first; set price_from=1 to skip them) or price_desc"`
	Limit      int     `json:"limit,omitempty" jsonschema:"ads to return, default 20"`
	Offset     int     `json:"offset,omitempty" jsonschema:"skip this many ads (paging); use the offset from the previous reply"`
}

type adIn struct {
	IDOrURL         string `json:"id_or_url" jsonschema:"numeric ad id (from search) or an olx.ua ad URL; a URL costs one extra request"`
	Photos          *int   `json:"photos,omitempty" jsonschema:"photo URLs to include: default 3, 0 for none"`
	FullDescription bool   `json:"full_description,omitempty" jsonschema:"do not truncate the description (default cuts at 2000 chars)"`
}

type watchAddIn struct {
	Name       string  `json:"name" jsonschema:"short unique name for this watch"`
	Query      string  `json:"query,omitempty" jsonschema:"free-text search"`
	CategoryID int     `json:"category_id,omitempty" jsonschema:"numeric category id"`
	CityID     int     `json:"city_id,omitempty" jsonschema:"numeric city id"`
	PriceFrom  float64 `json:"price_from,omitempty" jsonschema:"minimum price in UAH"`
	PriceTo    float64 `json:"price_to,omitempty" jsonschema:"maximum price in UAH"`
	Limit      int     `json:"limit,omitempty" jsonschema:"newest ads inspected per check, default and max 50 (one request)"`
}

type watchCheckIn struct {
	Name string `json:"name,omitempty" jsonschema:"watch to check; omit to check all watches"`
}

type watchNameIn struct {
	Name string `json:"name" jsonschema:"watch name"`
}

type emptyIn struct{}

// ---- registration ----------------------------------------------------------

func (s *Server) register(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "olx_categories",
		Description: "List OLX.ua top-level categories (id | name | slug). Built-in snapshot (or this session's last live refresh); no request unless refresh=true.",
		Annotations: readOnly("OLX categories"),
		InputSchema: schemaFor[categoriesIn](nil),
	}, s.categories)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "olx_search",
		Description: "Search OLX.ua ads. One ad per line: id | price | title | place | date | flags | url. " +
			"Flag 'promoted' marks paid-boost ads; they are real matches. Sort newest orders by last bump, not creation.",
		Annotations: readOnly("Search OLX"),
		InputSchema: schemaFor[searchIn](func(p map[string]*jsonschema.Schema) {
			p["sort"].Enum = []any{"relevance", "newest", "price_asc", "price_desc"}
			bounds(p["limit"], 1, olx.MaxLimit)
			bounds(p["offset"], 0, olx.MaxResults-1)
			bounds(p["price_from"], 0, 1e12)
			bounds(p["price_to"], 0, 1e12)
		}),
	}, s.search)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "olx_ad",
		Description: "Full detail of one OLX.ua ad: price, params, description, photos. Seller identity and phone are never returned.",
		Annotations: readOnly("OLX ad detail"),
		InputSchema: schemaFor[adIn](func(p map[string]*jsonschema.Schema) { bounds(p["photos"], 0, 10) }),
	}, s.ad)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "olx_watch_add",
		Description: "Save a search as a watch. olx_watch_check then reports only new ads and price drops. Re-adding a name with different filters replaces it and resets its baseline; identical filters change nothing.",
		Annotations: &mcp.ToolAnnotations{Title: "Add OLX watch", IdempotentHint: true, DestructiveHint: &yes, OpenWorldHint: &no},
		InputSchema: schemaFor[watchAddIn](func(p map[string]*jsonschema.Schema) { bounds(p["limit"], 1, 50) }),
	}, s.watchAdd)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "olx_watch_check",
		Description: "Re-run one watch (or all) over its 50 most recently bumped ads (not every listing). NEW = posted since the last check, OLD = posted earlier but first seen now, DROP = price fell. First check records a baseline.",
		Annotations: &mcp.ToolAnnotations{Title: "Check OLX watches", DestructiveHint: &no, OpenWorldHint: &yes},
		InputSchema: schemaFor[watchCheckIn](nil),
	}, s.watchCheck)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "olx_watch_list",
		Description: "List saved watches and when each was last checked.",
		Annotations: &mcp.ToolAnnotations{Title: "List OLX watches", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &no},
		InputSchema: schemaFor[emptyIn](nil),
	}, s.watchList)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "olx_watch_remove",
		Description: "Delete a watch and its remembered ads.",
		Annotations: &mcp.ToolAnnotations{Title: "Remove OLX watch", IdempotentHint: true, OpenWorldHint: &no},
		InputSchema: schemaFor[watchNameIn](nil),
	}, s.watchRemove)
}

// ---- stateless tools --------------------------------------------------------

func (s *Server) categories(ctx context.Context, _ *mcp.CallToolRequest, in categoriesIn) (*mcp.CallToolResult, any, error) {
	res, err := s.olx.Categories(ctx, in.Refresh)
	if err != nil {
		return nil, nil, err
	}
	return text(formatCategories(res))
}

func searchLabel(query string, category, city int) string {
	var parts []string
	if query != "" {
		parts = append(parts, "«"+query+"»")
	}
	if category > 0 {
		parts = append(parts, "category "+strconv.Itoa(category))
	}
	if city > 0 {
		parts = append(parts, "city "+strconv.Itoa(city))
	}
	if len(parts) == 0 {
		return "all ads"
	}
	return strings.Join(parts, " ")
}

func (s *Server) search(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, any, error) {
	res, err := s.olx.Search(ctx, olx.SearchParams{
		Query: in.Query, CategoryID: in.CategoryID, CityID: in.CityID,
		PriceFrom: in.PriceFrom, PriceTo: in.PriceTo, Sort: olx.Sort(in.Sort),
		Limit: in.Limit, Offset: in.Offset,
	})
	if err != nil {
		return nil, nil, err
	}
	return text(formatSearch(res, searchLabel(in.Query, in.CategoryID, in.CityID), s.now()))
}

func (s *Server) ad(ctx context.Context, _ *mcp.CallToolRequest, in adIn) (*mcp.CallToolResult, any, error) {
	id, err := s.olx.ResolveAdID(ctx, in.IDOrURL)
	if err != nil {
		return nil, nil, err
	}
	res, err := s.olx.Ad(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	photos := 3 // omitted: default; an explicit 0 really means none
	if in.Photos != nil {
		photos = max(0, *in.Photos)
	}
	limit := 2000
	if in.FullDescription {
		limit = 0
	}
	return text(formatAd(res, min(photos, 10), limit, s.now()))
}

// ---- watches -----------------------------------------------------------------

// watchFilters is the persisted form of a watch's search.
type watchFilters struct {
	Query      string  `json:"query,omitempty"`
	CategoryID int     `json:"category_id,omitempty"`
	CityID     int     `json:"city_id,omitempty"`
	PriceFrom  float64 `json:"price_from,omitempty"`
	PriceTo    float64 `json:"price_to,omitempty"`
}

func (f watchFilters) describe() string {
	var parts []string
	if f.Query != "" {
		parts = append(parts, "query="+strconv.Quote(f.Query))
	}
	if f.CategoryID > 0 {
		parts = append(parts, "category="+strconv.Itoa(f.CategoryID))
	}
	if f.CityID > 0 {
		parts = append(parts, "city="+strconv.Itoa(f.CityID))
	}
	if f.PriceFrom > 0 {
		parts = append(parts, "from="+strconv.FormatFloat(f.PriceFrom, 'f', -1, 64))
	}
	if f.PriceTo > 0 {
		parts = append(parts, "to="+strconv.FormatFloat(f.PriceTo, 'f', -1, 64))
	}
	if len(parts) == 0 {
		return "all ads"
	}
	return strings.Join(parts, " ")
}

func (s *Server) watchAdd(ctx context.Context, _ *mcp.CallToolRequest, in watchAddIn) (*mcp.CallToolResult, any, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 60 {
		return nil, nil, errors.New("name must be 1-60 characters")
	}
	f := watchFilters{
		Query: strings.Join(strings.Fields(in.Query), " "), CategoryID: in.CategoryID, CityID: in.CityID,
		PriceFrom: in.PriceFrom, PriceTo: in.PriceTo,
	}
	// The same rules olx_search applies, run before SQLite is opened, so a watch can
	// never be saved that every later check would reject or silently ignore.
	if err := (olx.SearchParams{Query: f.Query, CategoryID: f.CategoryID, CityID: f.CityID,
		PriceFrom: f.PriceFrom, PriceTo: f.PriceTo}).Validate(); err != nil {
		return nil, nil, err
	}
	if f.Query == "" && f.CategoryID == 0 && f.CityID == 0 {
		return nil, nil, errors.New("give at least a query, category_id or city_id; a watch on all of OLX is meaningless")
	}
	limit := in.Limit
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	st, err := s.openStore()
	if err != nil {
		return nil, nil, err
	}
	raw, _ := json.Marshal(f)
	changed, err := st.AddWatch(ctx, name, string(raw), limit)
	if err != nil {
		return nil, nil, err
	}
	if !changed {
		return text(fmt.Sprintf("watch %q already exists with these filters: left as is, its baseline is kept.", name))
	}
	return text(fmt.Sprintf("watch %q saved: %s (inspects the %d most recently bumped ads per check). The first olx_watch_check records a baseline.",
		name, f.describe(), limit))
}

func (s *Server) watchList(ctx context.Context, _ *mcp.CallToolRequest, _ emptyIn) (*mcp.CallToolResult, any, error) {
	st, err := s.openStore()
	if err != nil {
		return nil, nil, err
	}
	ws, err := st.ListWatches(ctx)
	if err != nil {
		return nil, nil, err
	}
	if len(ws) == 0 {
		return text("no watches. Create one with olx_watch_add.")
	}
	var b strings.Builder
	b.WriteString("name | filters | last checked\n")
	for _, w := range ws {
		var f watchFilters
		_ = json.Unmarshal([]byte(w.FiltersJSON), &f)
		last := "never"
		if !w.LastCheck.IsZero() {
			last = fmtAge(s.now().Sub(w.LastCheck)) + " ago"
		}
		fmt.Fprintf(&b, "%s | %s | %s\n", clean(w.Name), f.describe(), last)
	}
	return text(b.String())
}

func (s *Server) watchRemove(ctx context.Context, _ *mcp.CallToolRequest, in watchNameIn) (*mcp.CallToolResult, any, error) {
	st, err := s.openStore()
	if err != nil {
		return nil, nil, err
	}
	if err := st.RemoveWatch(ctx, in.Name); err != nil {
		return nil, nil, err
	}
	return text(fmt.Sprintf("watch %q removed", in.Name))
}

const baselinePreview = 10

func (s *Server) watchCheck(ctx context.Context, _ *mcp.CallToolRequest, in watchCheckIn) (*mcp.CallToolResult, any, error) {
	st, err := s.openStore()
	if err != nil {
		return nil, nil, err
	}
	// One check at a time per process. This must be taken BEFORE the revisions are read:
	// a call that read its revision and then queued would hold a revision the call ahead
	// of it is about to replace, and be refused for no reason. A waiting call still
	// honours its own context.
	select {
	case s.checkSem <- struct{}{}:
		defer func() { <-s.checkSem }()
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}

	var watches []store.Watch
	if in.Name != "" {
		w, err := st.GetWatch(ctx, in.Name)
		if err != nil {
			return nil, nil, err
		}
		watches = []store.Watch{w}
	} else if watches, err = st.ListWatches(ctx); err != nil {
		return nil, nil, err
	}
	if len(watches) == 0 {
		return text("no watches. Create one with olx_watch_add.")
	}

	var out strings.Builder
	for i, w := range watches {
		section, err := s.checkOne(ctx, st, w)
		if err != nil {
			var blocked *olx.BlockedError
			if len(watches) == 1 {
				return nil, nil, err
			}
			fmt.Fprintf(&out, "watch %q: ERROR %v\n", w.Name, err)
			if errors.As(err, &blocked) { // do not hammer a banned IP with the remaining watches
				fmt.Fprintf(&out, "skipped %d remaining watches\n", len(watches)-i-1)
				break
			}
			continue
		}
		out.WriteString(section)
	}
	return text(out.String())
}

func (s *Server) checkOne(ctx context.Context, st *store.Store, w store.Watch) (string, error) {
	var f watchFilters
	if err := json.Unmarshal([]byte(w.FiltersJSON), &f); err != nil {
		return "", fmt.Errorf("watch %q has corrupt filters: %w", w.Name, err)
	}
	res, err := s.olx.Search(ctx, olx.SearchParams{
		Query: f.Query, CategoryID: f.CategoryID, CityID: f.CityID,
		PriceFrom: f.PriceFrom, PriceTo: f.PriceTo,
		Sort: olx.SortNewest, Limit: w.MaxAds,
		MaxAge: -1, // a check must see current data, never a cached list
	})
	if err != nil {
		return "", err
	}
	if !res.Complete() {
		// Recording stale or truncated data would make "last checked" lie and could
		// hide new ads (they would later surface as OLD). Keep the typed cause so the
		// caller can tell an upstream refusal from anything else.
		return "", fmt.Errorf("could not get a complete, current result; nothing was recorded: %w", res.Cause)
	}

	obs := make([]store.Observed, len(res.Ads))
	byID := make(map[int64]olx.Ad, len(res.Ads))
	for i, a := range res.Ads {
		obs[i] = store.Observed{ID: a.ID, Price: a.Price.Value}
		byID[a.ID] = a
	}
	// w.Rev was read before the fetch: if the watch was replaced, recreated or checked
	// elsewhere since, Observe refuses and records nothing.
	diff, err := st.Observe(ctx, w.Name, w.Rev, obs)
	if err != nil {
		return "", err
	}
	window := windowNote(res)

	now := s.now()
	var b strings.Builder
	switch {
	case diff.FirstRun:
		fmt.Fprintf(&b, "watch %q: baseline recorded (%s; %s). Future checks report only changes.\n",
			w.Name, f.describe(), window)
		for i, id := range diff.New {
			if i == baselinePreview {
				fmt.Fprintf(&b, "... and %d more\n", len(diff.New)-baselinePreview)
				break
			}
			b.WriteString(adLine(byID[id], now) + "\n")
		}
	case len(diff.New) == 0 && len(diff.Drops) == 0:
		fmt.Fprintf(&b, "watch %q: nothing new (%s, last check %s ago)\n",
			w.Name, window, fmtAge(now.Sub(w.LastCheck)))
	default:
		// NEW = posted since the previous check. OLD = posted earlier but first seen by
		// this watch now: bumped back into the newest-50 window or boosted into view.
		var fresh, older []olx.Ad
		for _, id := range diff.New {
			if a := byID[id]; a.Created.After(w.LastCheck) {
				fresh = append(fresh, a)
			} else {
				older = append(older, a)
			}
		}
		fmt.Fprintf(&b, "watch %q: %d new, %d older, %d price drops (%s)\n", w.Name, len(fresh), len(older), len(diff.Drops), window)
		for _, a := range fresh {
			b.WriteString("NEW  " + adLine(a, now) + "\n")
		}
		for _, a := range older {
			b.WriteString("OLD  " + adLine(a, now) + "\n")
		}
		for _, d := range diff.Drops {
			a := byID[d.ID]
			fmt.Fprintf(&b, "DROP %d | %s -> %s | %s | %s\n", d.ID,
				strconv.FormatFloat(d.Old, 'f', -1, 64), strconv.FormatFloat(d.New, 'f', -1, 64), clean(a.Title), cleanURL(a.URL))
		}
	}
	return b.String(), nil
}
