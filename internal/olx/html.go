package olx

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/net/html"
)

// HTML is only used where OLX offers no JSON: the category menu (refresh only)
// and resolving an ad URL to its numeric id. Only data-testid/data-cy hooks are
// matched; hashed CSS classes churn constantly and are never used.

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasAttr(n *html.Node, key string) bool {
	for _, a := range n.Attr {
		if a.Key == key {
			return true
		}
	}
	return false
}

func findAll(n *html.Node, pred func(*html.Node) bool, visit func(*html.Node) bool) bool {
	if n.Type == html.ElementNode && pred(n) {
		if !visit(n) {
			return false
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if !findAll(c, pred, visit) {
			return false
		}
	}
	return true
}

func findFirst(n *html.Node, pred func(*html.Node) bool) (found *html.Node) {
	findAll(n, pred, func(m *html.Node) bool { found = m; return false })
	return found
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	var rec func(*html.Node)
	rec = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
			b.WriteByte(' ')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			rec(c)
		}
	}
	rec(n)
	return strings.Join(strings.Fields(b.String()), " ")
}

func digitsOnly(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}

// ParseCategories extracts the top-level category menu from the OLX home page.
func ParseCategories(r io.Reader) ([]Category, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return nil, err
	}
	row := findFirst(doc, func(n *html.Node) bool {
		return n.Data == "div" && attr(n, "data-testid") == "home-categories-menu-row"
	})
	if row == nil {
		return nil, errors.New("category menu not found in home page HTML")
	}
	var cats []Category
	seen := map[int]bool{}
	findAll(row, func(n *html.Node) bool { return n.Data == "a" }, func(a *html.Node) bool {
		href := attr(a, "href")
		id, _ := strconv.Atoi(digitsOnly(firstNonEmpty(attr(a, "data-cy"), attr(a, "data-testid"))))
		p := findFirst(a, func(n *html.Node) bool { return n.Data == "p" && hasAttr(n, "data-nx-name") })
		if p == nil {
			p = findFirst(a, func(n *html.Node) bool { return n.Data == "p" })
		}
		// skip promo/external links and id-less entries
		if p == nil || id <= 0 || seen[id] || !strings.HasPrefix(href, "/") || strings.Contains(href, "utm_") {
			return true
		}
		seen[id] = true
		cats = append(cats, Category{ID: id, Name: nodeText(p), Slug: attr(a, "data-path")})
		return true
	})
	if len(cats) == 0 {
		return nil, errors.New("category menu is empty")
	}
	return cats, nil
}

var adFooterIDRe = regexp.MustCompile(`ID[:\s]+(\d+)`)

// parseAdPageID reads the numeric ad id from the "ID: 123" footer of an ad page.
func parseAdPageID(r io.Reader) (int64, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return 0, err
	}
	footer := findFirst(doc, func(n *html.Node) bool { return attr(n, "data-cy") == "ad-footer-bar-section" })
	if footer == nil {
		return 0, errors.New("ad footer not found (ad removed, or OLX changed its page)")
	}
	m := adFooterIDRe.FindStringSubmatch(nodeText(footer))
	if m == nil {
		return 0, errors.New("ad id not found in page footer")
	}
	return strconv.ParseInt(m[1], 10, 64)
}

// ---- categories -----------------------------------------------------------

//go:embed categories.json
var embeddedCategoriesJSON []byte

var (
	embeddedOnce sync.Once
	embeddedCats []Category
)

func embeddedCategories() []Category {
	embeddedOnce.Do(func() { _ = json.Unmarshal(embeddedCategoriesJSON, &embeddedCats) })
	return embeddedCats
}

// CategoriesResult is the outcome of Client.Categories.
type CategoriesResult struct {
	Categories []Category
	Source     string // "snapshot" or "live"
	Warning    string
}

// Categories returns the top-level categories. Categories change rarely, so
// without refresh no request is made: the answer is the last live refresh of this
// process if there was one, else the built-in snapshot. With refresh the live menu
// is always fetched (subject to the shared limiter), whatever is cached.
func (c *Client) Categories(ctx context.Context, refresh bool) (*CategoriesResult, error) {
	snap := &CategoriesResult{Categories: embeddedCategories(), Source: "snapshot"}
	if !refresh {
		if hit, ok := c.cats.Get("live"); ok && hit.Fresh {
			return &CategoriesResult{Categories: hit.Value, Source: "live"}, nil
		}
		return snap, nil
	}
	cats, err := func() ([]Category, error) {
		body, err := c.get(ctx, c.cfg.BaseURL+"/uk/", "text/html")
		if err != nil {
			return nil, err
		}
		return ParseCategories(bytes.NewReader(body))
	}()
	if err != nil {
		snap.Warning = "live refresh failed, showing built-in snapshot: " + err.Error()
		return snap, nil
	}
	c.cats.Set("live", cats)
	return &CategoriesResult{Categories: cats, Source: "live"}, nil
}

// ---- ad references ---------------------------------------------------------

// ResolveAdID turns a numeric id or an olx.ua ad URL into the numeric id.
// URL slugs ("...-ID11nFAj.html") are not numerically decodable, so a URL
// costs one HTML request, remembered afterwards.
func (c *Client) ResolveAdID(ctx context.Context, ref string) (int64, error) {
	ref = strings.TrimSpace(ref)
	if n, err := strconv.ParseInt(ref, 10, 64); err == nil && n > 0 {
		return n, nil
	}
	u, err := url.Parse(ref)
	if err != nil || u.Host == "" {
		return 0, badInput("expected a numeric ad id or an https://www.olx.ua/... ad URL, got %q", ref)
	}
	if u.Scheme == "http" { // pasted links: upgrade the scheme, the host policy below still decides
		u.Scheme = "https"
	}
	if err := originAllowed(u); err != nil {
		return 0, badInput("expected a numeric ad id or an https://www.olx.ua/... ad URL: %v", err)
	}
	norm := "https://" + u.Host + u.Path
	if hit, ok := c.urlIDs.Get(norm); ok {
		return hit.Value, nil
	}
	v, err, _ := c.sf.Do("url:"+norm, func() (any, error) {
		body, err := c.get(ctx, norm, "text/html")
		if err != nil {
			return nil, err
		}
		id, err := parseAdPageID(bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("resolving %s: %w", norm, err)
		}
		c.urlIDs.Set(norm, id)
		return id, nil
	})
	if err != nil {
		return 0, err
	}
	return v.(int64), nil
}
