package main

// How much Emissio pays one invoice, in each asset it pays.
//
// A receive code with an amount carries an invoice in the asset it asks for:
// a Bitcoin invoice for BTC, or a Sequentia invoice naming its asset in the
// tagged field `a` (type 29, the asset id in display order, as the web
// wallet's bolt11.js reads it). Emissio pays a BTC invoice of up to
// maxInvoiceSats, and an invoice in a Sequentia asset of up to about
// maxInvoiceUSD of it at the price feed's price, rounded down to a round
// figure (10 USDX, 5 EURX, 0.002 GOLD), so the limit reads as an amount of
// that asset and not as a count of its smallest units.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	maxInvoiceSats = 10_000 // the most Emissio pays a BTC invoice
	maxInvoiceUSD  = 10.0   // about the most it pays an invoice in a Sequentia asset
	capsFresh      = 30 * time.Minute
	capsRefresh    = 3 * time.Minute
)

// invoiceCap is the most Emissio pays one invoice in one asset.
type invoiceCap struct {
	Asset  string // asset id, or "btc"
	Ticker string
	Atoms  int64
	Text   string // the limit as a person reads it: "10 USDX"
}

type invoiceCaps struct {
	at   time.Time
	list []invoiceCap // BTC first, then by ticker
}

// sequentiaNetworks are the invoice prefixes of Sequentia networks; every
// other prefix is a Bitcoin network's.
var sequentiaNetworks = map[string]bool{"sqt": true, "tsqt": true, "sqrt": true}

// invoiceAsset reads which asset an invoice is paid in: "btc" for a Bitcoin
// invoice, the asset id for a Sequentia one.
func invoiceAsset(inv string) (string, error) {
	m := bolt11Re.FindStringSubmatch(strings.TrimSpace(inv))
	if m == nil {
		return "", errors.New("not an invoice that names an amount")
	}
	if !sequentiaNetworks[strings.ToLower(m[1])] {
		return "btc", nil
	}
	_, _, field, err := invoiceField(inv, 29, 52)
	if err != nil || len(field) != 32 {
		return "", errors.New("a Sequentia invoice that names no valid asset")
	}
	return hex.EncodeToString(field), nil
}

// BOLT11 extends bech32 beyond the address length limit. Bound the work
// before decoding or hashing input supplied by the account.
const maxInvoiceLength = 8192

// invoiceField returns the HRP, data including the signature, and the
// requested fixed-size field, or nil for an absent field.
func invoiceField(inv string, tag, size int) (string, []int, []byte, error) {
	inv = strings.TrimSpace(inv)
	hrp, data, checksum, err := bech32DecodeLimit(inv, maxInvoiceLength)
	if err != nil || checksum != bech32Const || !bolt11Re.MatchString(inv) || len(data) < 7+104 {
		return "", nil, nil, errors.New("invalid invoice")
	}
	var field []byte
	// Skip the timestamp and keep the signature outside the tag reader.
	for tags := data[7 : len(data)-104]; len(tags) > 0; {
		if len(tags) < 3 {
			return "", nil, nil, errors.New("short invoice tag")
		}
		typ, n := tags[0], tags[1]<<5|tags[2]
		tags = tags[3:]
		if n > len(tags) {
			return "", nil, nil, errors.New("short invoice field")
		}
		if typ == tag {
			if field != nil || n != size {
				return "", nil, nil, errors.New("invalid or duplicate invoice field")
			}
			field, err = convertBits(tags[:n], 5, 8, false)
			if err != nil {
				return "", nil, nil, err
			}
		}
		tags = tags[n:]
	}
	return hrp, data, field, nil
}

func invoicePaymentHash(inv string) (string, error) {
	_, _, hash, err := invoiceField(inv, 1, 52)
	if err != nil || len(hash) != 32 {
		return "", errors.New("missing or invalid invoice payment hash")
	}
	return hex.EncodeToString(hash), nil
}

func invoicePayeePubkey(inv string) (string, error) {
	hrp, data, named, err := invoiceField(inv, 19, 53)
	if err != nil {
		return "", err
	}
	end := len(data) - 104
	sig, err := convertBits(data[end:], 5, 8, false)
	if err != nil || len(sig) != 65 {
		return "", errors.New("invalid invoice signature")
	}
	packed, err := convertBits(data[:end], 5, 8, true)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(append([]byte(hrp), packed...))
	pub, err := recoverPubkey(digest[:], sig[:64], int(sig[64]))
	if err != nil {
		return "", err
	}
	// An explicit payee must also be the signer.
	if named != nil && !bytes.Equal(named, pub) {
		return "", errors.New("invoice signature does not match payee")
	}
	return hex.EncodeToString(pub), nil
}

func parseInvoiceNodes(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var nodes []string
	for _, part := range strings.Split(raw, ",") {
		key := strings.ToLower(strings.TrimSpace(part))
		pub, err := hex.DecodeString(key)
		if err != nil {
			return nil, err
		}
		if _, err := decompress(pub); err != nil {
			return nil, err
		}
		nodes = append(nodes, key)
	}
	return nodes, nil
}

// roundDown is the largest of 1, 2 or 5 times a power of ten not above v,
// as its digit and exponent: 8.97 is 5e0, 0.00245 is 2e-3.
func roundDown(v float64) (digit int64, exp int) {
	exp = int(math.Floor(math.Log10(v)))
	m := v / math.Pow(10, float64(exp))
	if m >= 9.999999 { // log10 rounding just under a power of ten
		exp++
		m = 1
	}
	switch {
	case m >= 5:
		return 5, exp
	case m >= 2:
		return 2, exp
	}
	return 1, exp
}

// decimalText writes digit × 10^exp without trailing zeros: 10, 0.002.
func decimalText(digit int64, exp int) string {
	if exp >= 0 {
		return strconv.FormatInt(digit*int64(math.Pow10(exp)), 10)
	}
	return "0." + strings.Repeat("0", -exp-1) + strconv.FormatInt(digit, 10)
}

// assetCap is the limit for one Sequentia asset at a price in USD.
func assetCap(asset, ticker string, precision int, price float64) (invoiceCap, bool) {
	if price <= 0 || math.IsNaN(price) || math.IsInf(price, 0) {
		return invoiceCap{}, false
	}
	digit, exp := roundDown(maxInvoiceUSD / price)
	if exp+precision < 0 || exp+precision > 15 {
		return invoiceCap{}, false // below one atom, or absurdly many
	}
	return invoiceCap{Asset: asset, Ticker: ticker, Atoms: digit * int64(math.Pow10(exp+precision)),
		Text: decimalText(digit, exp) + " " + ticker}, true
}

func btcCap() invoiceCap {
	return invoiceCap{Asset: "btc", Ticker: "BTC", Atoms: maxInvoiceSats,
		Text: decimalText(roundDown(float64(maxInvoiceSats)/1e8)) + " BTC"}
}

// invoiceCaps is the limit in every asset Emissio pays: BTC, and each
// Sequentia asset it holds whose ticker the registry names and whose price
// the feed gives. Worked out at most every few minutes; on a failure the
// last list stands, or BTC alone.
func (a *App) invoiceCaps() []invoiceCap {
	if a.arcaWorker != nil {
		return a.shownCaps()
	}
	a.capsMu.Lock()
	if a.caps.list != nil && time.Since(a.caps.at) < capsRefresh {
		list := a.caps.list
		a.capsMu.Unlock()
		return list
	}
	a.capsMu.Unlock()
	list, err := a.workOutCaps()
	a.capsMu.Lock()
	defer a.capsMu.Unlock()
	if err != nil {
		log.Printf("invoice limits: %v", err)
		if a.caps.list != nil {
			return a.caps.list
		}
	}
	a.caps = invoiceCaps{at: time.Now(), list: list}
	return list
}

// shownCaps is the last list worked out, without waiting for a new one: what
// a task page shows. BTC alone until the first list is in.
func (a *App) shownCaps() []invoiceCap {
	a.capsMu.Lock()
	defer a.capsMu.Unlock()
	if a.caps.list == nil || time.Since(a.caps.at) >= capsFresh {
		return []invoiceCap{btcCap()}
	}
	return a.caps.list
}

func (a *App) workOutCaps() ([]invoiceCap, error) {
	list := []invoiceCap{btcCap()}
	if a.cfg.PricesURL == "" || a.cfg.RegistryURL == "" || !a.arcaOn() {
		return list, nil
	}
	var bal struct {
		Arca map[string]map[string]string `json:"arca"`
	}
	if err := a.arca(2*time.Minute, &bal, "balance", "--without-bitcoin"); err != nil {
		return list, err
	}
	var prices map[string]struct {
		Price float64 `json:"price"`
	}
	if err := getJSONContext(a.walletContext(), a.cfg.PricesURL, &prices); err != nil {
		return list, err
	}
	var more []invoiceCap
	for asset := range bal.Arca {
		if a.arcaYield != nil {
			a.arcaYield()
		}
		var reg struct {
			Contract struct {
				Ticker    string `json:"ticker"`
				Precision *int   `json:"precision"`
			} `json:"contract"`
		}
		if getJSONContext(a.walletContext(), a.cfg.RegistryURL+"/"+asset, &reg) != nil || reg.Contract.Ticker == "" {
			continue
		}
		precision := 0
		if reg.Contract.Precision != nil {
			precision = *reg.Contract.Precision
		}
		t := reg.Contract.Ticker
		p, ok := prices[t]
		if !ok && len(t) > 1 && t[0] == 't' {
			p, ok = prices[t[1:]] // the feed names a testnet asset without its t
		}
		if !ok {
			continue
		}
		if c, ok := assetCap(asset, t, precision, p.Price); ok {
			more = append(more, c)
		}
	}
	sort.Slice(more, func(i, j int) bool { return more[i].Ticker < more[j].Ticker })
	return append(list, more...), nil
}

func getJSON(url string, out any) error {
	return getJSONContext(context.Background(), url, out)
}
func getJSONContext(ctx context.Context, url string, out any) error {
	c := http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// capsText lists the limits: "0.0001 BTC (10,000 sats), 5 EURX, 10 USDX".
func capsText(list []invoiceCap) string {
	parts := make([]string, len(list))
	for i, c := range list {
		parts[i] = c.Text
		if c.Asset == "btc" {
			parts[i] += " (" + groupThousands(c.Atoms) + " sats)"
		}
	}
	return strings.Join(parts, ", ")
}

func groupThousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// invoiceRefusal says why Emissio does not pay an invoice for amt in asset,
// or "" when it pays it.
func (a *App) invoiceRefusal(asset string, amt int64) string {
	list := a.invoiceCaps()
	if (a.arcaWorker != nil || a.arcaContext != nil) && asset != "btc" {
		a.capsMu.Lock()
		fresh := a.caps.list != nil && time.Since(a.caps.at) < capsFresh
		a.capsMu.Unlock()
		if !fresh {
			return "Invoice limits are updating. Try again shortly."
		}
	}
	for _, c := range list {
		if c.Asset != asset {
			continue
		}
		if amt <= c.Atoms {
			return ""
		}
		return fmt.Sprintf("That invoice asks more than Emissio pays. Emissio pays an invoice in %s of up to %s. Make a new receive code for at most that much. In every asset, Emissio pays up to: %s.",
			c.Ticker, c.Text, capsText(list))
	}
	return "Emissio does not pay invoices in that asset. It pays invoices of up to: " + capsText(list) + "."
}
