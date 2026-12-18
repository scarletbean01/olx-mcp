package olx

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

const homeSnippet = `<html><body><div data-testid="home-categories-menu-row">
<a href="/uk/elektronika/" data-path="elektronika" data-cy="cat-891"><p data-nx-name="P1">Електроніка</p></a>
<a href="/uk/dim-i-sad/" data-path="dim-i-sad" data-testid="cat-899"><span><p>Дім і сад</p></span></a>
<a href="https://business.olx.ua/" data-cy="cat-1"><p data-nx-name="P1">Бізнес</p></a>
<a href="/uk/promo/?utm_source=x" data-cy="cat-2"><p data-nx-name="P1">Акція</p></a>
<a href="/uk/nodigits/" data-cy="cat-"><p>Без id</p></a>
<a href="/uk/elektronika/" data-path="elektronika" data-cy="cat-891"><p>Дубль</p></a>
</div></body></html>`

func TestParseCategories(t *testing.T) {
	cats, err := ParseCategories(strings.NewReader(homeSnippet))
	if err != nil {
		t.Fatal(err)
	}
	want := []Category{
		{ID: 891, Name: "Електроніка", Slug: "elektronika"},
		{ID: 899, Name: "Дім і сад", Slug: "dim-i-sad"},
	}
	if len(cats) != len(want) {
		t.Fatalf("got %+v, want %+v", cats, want)
	}
	for i := range want {
		if cats[i] != want[i] {
			t.Errorf("cats[%d] = %+v, want %+v", i, cats[i], want[i])
		}
	}
}

func TestParseCategoriesMissingMenu(t *testing.T) {
	if _, err := ParseCategories(strings.NewReader("<html><body>nope</body></html>")); err == nil {
		t.Fatal("expected an error when the menu is missing")
	}
}

func TestEmbeddedCategories(t *testing.T) {
	cats := embeddedCategories()
	if len(cats) < 5 {
		t.Fatalf("embedded snapshot too small (%d); regenerate with OLX_UPDATE_CATEGORIES", len(cats))
	}
	seen := map[int]bool{}
	for _, c := range cats {
		if c.ID <= 0 || c.Name == "" || seen[c.ID] {
			t.Fatalf("bad or duplicate category %+v", c)
		}
		seen[c.ID] = true
	}
}

func TestCategoriesDefaultsToSnapshotWithoutNetwork(t *testing.T) {
	c := New(DefaultConfig())
	c.cfg.BaseURL = "http://127.0.0.1:1" // would fail if touched
	res, err := c.Categories(context.Background(), false)
	if err != nil || res.Source != "snapshot" || len(res.Categories) == 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

// TestUpdateCategories regenerates categories.json from a captured OLX home
// page. It is skipped unless OLX_UPDATE_CATEGORIES points at the HTML file:
//
//	OLX_UPDATE_CATEGORIES=/path/home.html go test ./internal/olx -run UpdateCategories
func TestUpdateCategories(t *testing.T) {
	path := os.Getenv("OLX_UPDATE_CATEGORIES")
	if path == "" {
		t.Skip("set OLX_UPDATE_CATEGORIES=<home page html> to regenerate categories.json")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cats, err := ParseCategories(f)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.MarshalIndent(cats, "", " ")
	if err := os.WriteFile("categories.json", append(out, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %d categories", len(cats))
}
