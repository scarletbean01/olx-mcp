package server

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"olx-mcp/internal/olx"
)

// Output is plain text, one ad per line, pipe-delimited:
//
//	id | price | title | place | date | flags | url
//
// Compared with JSON this repeats no keys, which is where most tokens go on a
// 20-ad page. The column legend lives once in the tool description.

func clean(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	return strings.ReplaceAll(s, "|", "/")
}

func fmtDate(t, now time.Time) string {
	switch {
	case t.IsZero():
		return "-"
	case t.Year() == now.Year():
		return t.Format("01-02 15:04")
	default:
		return t.Format("2006-01-02")
	}
}

func fmtPrice(p olx.Price) string {
	switch {
	case p.Label != "":
		return clean(p.Label)
	case p.Value != nil:
		return strconv.FormatFloat(*p.Value, 'f', -1, 64) + " " + p.Currency
	case p.Negotiable:
		return "договірна"
	}
	return "-"
}

func place(a olx.Ad) string {
	if a.District != "" && a.City != "" {
		return clean(a.City + ", " + a.District)
	}
	return clean(firstNonEmpty(a.City, a.Region))
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

func flags(a olx.Ad) string {
	var f []string
	if a.State != "" {
		f = append(f, strings.ToLower(clean(a.State)))
	}
	if a.Delivery {
		f = append(f, "delivery")
	}
	if a.Business {
		f = append(f, "biz")
	}
	if a.Promoted {
		f = append(f, "promoted")
	}
	return strings.Join(f, ",")
}

func adLine(a olx.Ad, now time.Time) string {
	return fmt.Sprintf("%d | %s | %s | %s | %s | %s | %s",
		a.ID, fmtPrice(a.Price), clean(a.Title), place(a), fmtDate(a.Created, now), flags(a), a.URL)
}

func fmtAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

func staleNote(stale bool, age time.Duration, warning string) string {
	switch {
	case stale:
		return fmt.Sprintf("WARNING: STALE data, cached %s ago. %s\n", fmtAge(age), warning)
	case warning != "":
		return "WARNING: " + warning + "\n"
	}
	return ""
}

func formatSearch(res *olx.SearchResult, label string, now time.Time) string {
	var b strings.Builder
	b.WriteString(staleNote(res.Stale, res.Age, res.Warning))
	if len(res.Ads) == 0 {
		fmt.Fprintf(&b, "0 results for %s", label)
		if res.Offset > 0 {
			fmt.Fprintf(&b, " at offset %d", res.Offset)
		}
		b.WriteByte('\n')
		return b.String()
	}
	fmt.Fprintf(&b, "%d-%d of ~%d for %s", res.Offset+1, res.Offset+len(res.Ads), res.Total, label)
	b.WriteByte('\n')
	for _, a := range res.Ads {
		b.WriteString(adLine(a, now))
		b.WriteByte('\n')
	}
	if res.More {
		fmt.Fprintf(&b, "more: offset=%d\n", res.Offset+len(res.Ads))
	}
	return b.String()
}

func truncateRunes(s string, n int) (string, int) {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s, 0
	}
	r := []rune(s)
	return strings.TrimRight(string(r[:n]), " \n"), len(r) - n
}

func formatAd(r *olx.AdResult, photos, descLimit int, now time.Time) string {
	a := r.Ad
	var b strings.Builder
	b.WriteString(staleNote(r.Stale, r.Age, r.Warning))
	fmt.Fprintf(&b, "%d | %s\n", a.ID, clean(a.Title))
	fmt.Fprintf(&b, "price: %s | place: %s | posted: %s", fmtPrice(a.Price), place(a), fmtDate(a.Created, now))
	if !a.Refreshed.IsZero() && a.Refreshed.Sub(a.Created) > time.Hour {
		fmt.Fprintf(&b, " (bumped %s)", fmtDate(a.Refreshed, now))
	}
	if f := flags(a); f != "" {
		fmt.Fprintf(&b, " | %s", f)
	}
	fmt.Fprintf(&b, "\n%s\n", a.URL)
	if len(a.Params) > 0 {
		parts := make([]string, 0, len(a.Params))
		for _, p := range a.Params {
			parts = append(parts, clean(firstNonEmpty(p.Name, p.Key))+": "+clean(p.Label))
		}
		fmt.Fprintf(&b, "params: %s\n", strings.Join(parts, "; "))
	}
	if a.Description != "" {
		desc, cut := truncateRunes(a.Description, descLimit)
		fmt.Fprintf(&b, "description:\n%s\n", desc)
		if cut > 0 {
			fmt.Fprintf(&b, "[truncated, %d more chars; pass full_description=true]\n", cut)
		}
	}
	if n := min(photos, len(a.Photos)); n > 0 {
		fmt.Fprintf(&b, "photos (%d of %d): %s\n", n, len(a.Photos), strings.Join(a.Photos[:n], " "))
	}
	return b.String()
}

func formatCategories(res *olx.CategoriesResult) string {
	var b strings.Builder
	if res.Warning != "" {
		b.WriteString("WARNING: " + res.Warning + "\n")
	}
	fmt.Fprintf(&b, "top-level categories (%s); id | name | slug\n", res.Source)
	for _, c := range res.Categories {
		fmt.Fprintf(&b, "%d | %s | %s\n", c.ID, clean(c.Name), c.Slug)
	}
	return b.String()
}
