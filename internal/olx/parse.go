package olx

import (
	"encoding/json"
	"errors"
	"html"
	"regexp"
	"strings"
	"time"
)

var (
	brRe    = regexp.MustCompile(`(?i)<br\s*/?>`)
	tagRe   = regexp.MustCompile(`<[^>]+>`)
	blankRe = regexp.MustCompile(`\n{3,}`)
	photoRe = strings.NewReplacer("{width}", "800", "{height}", "600")
)

func cleanText(s string) string {
	s = brRe.ReplaceAllString(s, "\n")
	s = tagRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "\r", "")
	s = blankRe.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

type rawName struct {
	Name string `json:"name"`
}

type rawParam struct {
	Key   string          `json:"key"`
	Name  string          `json:"name"`
	Value json.RawMessage `json:"value"`
}

type rawParamValue struct {
	Value      json.RawMessage `json:"value"`
	Currency   string          `json:"currency"`
	Label      string          `json:"label"`
	Negotiable bool            `json:"negotiable"`
}

type rawOffer struct {
	ID              int64      `json:"id"`
	URL             string     `json:"url"`
	Title           string     `json:"title"`
	Description     string     `json:"description"`
	CreatedTime     string     `json:"created_time"`
	LastRefreshTime string     `json:"last_refresh_time"`
	Params          []rawParam `json:"params"`
	Location        struct {
		City     rawName `json:"city"`
		District rawName `json:"district"`
		Region   rawName `json:"region"`
	} `json:"location"`
	Photos []struct {
		Link string `json:"link"`
	} `json:"photos"`
	Delivery struct {
		Rock struct {
			Active bool `json:"active"`
		} `json:"rock"`
	} `json:"delivery"`
	PayAndShip struct {
		SellerPaidDeliveryEnabled bool `json:"sellerPaidDeliveryEnabled"`
	} `json:"payAndShip"`
	Business bool `json:"business"`
}

// parseOffer is tolerant by design: unknown fields are ignored and a param
// whose value has an unexpected shape is skipped rather than failing the ad.
func parseOffer(data []byte) (Ad, error) {
	var r rawOffer
	if err := json.Unmarshal(data, &r); err != nil {
		return Ad{}, err
	}
	if r.ID == 0 {
		return Ad{}, errors.New("offer without id")
	}
	ad := Ad{
		ID:          r.ID,
		Title:       strings.TrimSpace(r.Title),
		URL:         r.URL,
		City:        r.Location.City.Name,
		District:    r.Location.District.Name,
		Region:      r.Location.Region.Name,
		Delivery:    r.Delivery.Rock.Active || r.PayAndShip.SellerPaidDeliveryEnabled,
		Business:    r.Business,
		Description: cleanText(r.Description),
	}
	ad.Created, _ = time.Parse(time.RFC3339, r.CreatedTime)
	ad.Refreshed, _ = time.Parse(time.RFC3339, r.LastRefreshTime)
	for _, ph := range r.Photos {
		if ph.Link != "" {
			ad.Photos = append(ad.Photos, photoRe.Replace(ph.Link))
		}
	}
	for _, p := range r.Params {
		var v rawParamValue
		if json.Unmarshal(p.Value, &v) != nil {
			continue
		}
		if p.Key == "price" {
			ad.Price = Price{Currency: v.Currency, Label: v.Label, Negotiable: v.Negotiable}
			// A pointer, so JSON null or a missing value stays "unknown" instead of
			// decoding to 0, which would sort as free and fake a later price drop.
			var f *float64
			if json.Unmarshal(v.Value, &f) == nil && f != nil {
				ad.Price.Value = f
			}
			continue
		}
		if v.Label == "" {
			continue
		}
		ad.Params = append(ad.Params, Param{Key: p.Key, Name: p.Name, Label: v.Label})
		if p.Key == "state" {
			ad.State = v.Label
		}
	}
	return ad, nil
}

// searchPage is the envelope of GET /api/v1/offers.
type searchPage struct {
	Data     json.RawMessage `json:"data"` // raw: missing/null must not look like an empty list
	Metadata struct {
		VisibleTotalCount int `json:"visible_total_count"`
		Source            struct {
			Promoted []int `json:"promoted"`
		} `json:"source"`
	} `json:"metadata"`
}
