package main

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

// realRecord is a coin record a real arca wallet made on a private chain,
// with the owner nonce that wallet keeps for the coin in its own store.
type realRecord struct {
	Name, Kind, Nonce, Record string
	Owner                     string // the owner the library's own reader names
	Library                   string // the library versions that read it
}

var (
	realOnce sync.Once
	realRecs []realRecord
)

// realRecords reads testdata/arca-records.json: records copied from arca
// wallets of a private-chain test run, both format versions, batch leaves,
// a board, fills, and transfers whose inputs are a board, a fill or another
// transfer.
func realRecords(t *testing.T) []realRecord {
	realOnce.Do(func() {
		b, err := os.ReadFile("testdata/arca-records.json")
		if err == nil {
			json.Unmarshal(b, &realRecs)
		}
	})
	if len(realRecs) == 0 {
		t.Fatal("no real records")
	}
	return realRecs
}

func realOf(t *testing.T, kind string, size int) []byte {
	for _, r := range realRecords(t) {
		b, _ := hex.DecodeString(r.Record)
		if r.Kind == kind && (size == 0 || len(b) == size) {
			return b
		}
	}
	t.Fatalf("no real %s record of %d bytes", kind, size)
	return nil
}

// realNamed is the real record the fixture names: "paid", a transfer's coin;
// "spends-paid", a coin of the transfer that spent it; "change-of-paid", the
// other coin of the transfer that made "paid"; "spends-fill", a version 2
// transfer spending the fill "fill-paid", which spent the batch leaf
// "in-spends-fill".
func realNamed(t *testing.T, name string) []byte {
	for _, r := range realRecords(t) {
		if r.Name == name {
			b, _ := hex.DecodeString(r.Record)
			return b
		}
	}
	t.Fatalf("no real record %q", name)
	return nil
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// synthRecord is the record of a transfer, in arca's version 1 form, whose
// own leaf is owner and nonce: it spends input (a record without its
// version byte; a real batch leaf when nil) and pays one output to script.
func synthRecord(t *testing.T, input []byte, owner, nonce string, script []byte) string {
	return hex.EncodeToString(synthTransfer(t, input, owner, nonce, script, strings.Repeat("ab", 32)))
}

// synthTransfer writes one output per asset ID, including any repeats.
func synthTransfer(t *testing.T, input []byte, owner, nonce string, script []byte, assets ...string) []byte {
	t.Helper()
	if input == nil {
		input = realOf(t, "batch", 362)[1:]
	}
	var w bytes.Buffer
	w.Write([]byte{coinRecordVersion, 1, 1})
	w.Write(input)
	w.Write(make([]byte, 8+4*64)) // checkpoint value, four signatures
	if input[0] == 10 {
		w.WriteByte(0) // claim with a preimage
		w.Write(make([]byte, 32))
	}
	w.WriteByte(byte(len(assets)))
	for i, asset := range assets {
		id, err := hex.DecodeString(asset)
		if err != nil || len(id) != 32 {
			t.Fatalf("invalid asset ID %q", asset)
		}
		w.Write(id)
		binary.Write(&w, binary.LittleEndian, uint64(1000+i))
		w.WriteByte(byte(len(script))) // a compact size under 0xfd
		w.Write(script)
	}
	w.WriteByte(0) // index
	o, _ := hex.DecodeString(owner)
	n, _ := hex.DecodeString(nonce)
	w.Write(o)
	w.Write(n)
	w.Write(make([]byte, 32+2)) // creator nonce, exit delay
	return w.Bytes()
}

func TestInspectRecordSwapHistory(t *testing.T) {
	owner, nonce := randHex(32), randHex(32)
	first, other := strings.Repeat("ab", 32), strings.Repeat("ab", 31)+"ac"
	multi := synthTransfer(t, nil, owner, nonce, nil, first, first, other, first)
	single := synthTransfer(t, nil, owner, nonce, nil, first, first)
	htlc1 := append(bytes.Clone(single), make([]byte, 1+32+4+2)...)
	htlc1[1] = 3
	// The exit flag follows the batch input, checkpoint and signatures.
	batch := realOf(t, "batch", 362)[1:]
	two := synthTransfer(t, batch, owner, nonce, nil, first, other)
	outputCount := 3 + len(batch) + 8 + 4*64
	withExit := slices.Insert(bytes.Clone(two), outputCount, 1)
	withExit[0] = coinRecordVersionExit
	zeroFirst, zeroSecond := bytes.Clone(two), bytes.Clone(two)
	firstAmount := outputCount + 1 + 32
	binary.LittleEndian.PutUint64(zeroFirst[firstAmount:], 0)
	binary.LittleEndian.PutUint64(zeroSecond[firstAmount+32+8+1:], 0)

	// The payment, change and htlc-2 fixtures all pay the same two assets.
	// Give their outputs a single asset ID to isolate change and the lock.
	oneAsset := func(name string) []byte {
		a, _ := hex.DecodeString("00af1bea8b40667722f77c461817ac93873ca23f29391dff33132ec6b9b8b77f")
		b, _ := hex.DecodeString("6f36144e428cbf16bdb960b49200014f9636463f9385c79fa4228277c5270675")
		return bytes.ReplaceAll(realNamed(t, name), b, a)
	}
	for _, tc := range []struct {
		name string
		raw  []byte
		want bool
	}{
		{"last byte differs", multi, true},
		{"version 2 multi-asset transfer", withExit, true},
		{"zero first asset", zeroFirst, false},
		{"zero second asset", zeroSecond, false},
		{"same asset with change", single, false},
		{"same-asset payment", oneAsset("paid"), false},
		{"same-asset change", oneAsset("change-of-paid"), false},
		{"single-asset htlc-1", htlc1, false},
		{"single-asset htlc-2", oneAsset("htlc-2 rd1"), false},
		{"different assets in separate transfers", synthTransfer(t, single[1:], owner, nonce, nil, other), false},
		{"version 2 fill", realNamed(t, "fill-paid"), true},
		{"version 2 ancestor fill", realNamed(t, "spends-fill"), true},
		{"multi-asset htlc-2", realNamed(t, "htlc-2 rd1"), true},
	} {
		if _, named, swapped, err := inspectRecord(tc.raw); err != nil || !named || swapped != tc.want {
			t.Errorf("%s: named = %v, swapped = %v, err = %v", tc.name, named, swapped, err)
		}
	}
	for _, bad := range [][]byte{multi[:len(multi)-1], append(multi, 0)} {
		if leaf, named, swapped, err := inspectRecord(bad); err != errRecord || named || swapped || leaf != (recLeaf{}) {
			t.Errorf("damaged record: leaf = %+v, named = %v, swapped = %v, err = %v", leaf, named, swapped, err)
		}
	}
}

func TestInspectRecordExcluding(t *testing.T) {
	paying := recLeaf{randHex(32), randHex(32)}
	earlier := recLeaf{randHex(32), randHex(32)}
	asset, other := randHex(32), randHex(32)
	trade := synthTransfer(t, nil, randHex(32), randHex(32), nil, asset, other)
	fill := realOf(t, "fill", 1626)
	taker, named, err := ownLeaf(fill)
	if err != nil || !named || taker.Owner == "" {
		t.Fatal("expected a fill with a taker leaf")
	}
	payment := func(input []byte) []byte {
		return synthTransfer(t, input[1:], paying.Owner, paying.Nonce, nil, asset)
	}
	received := synthTransfer(t, trade[1:], earlier.Owner, earlier.Nonce, nil, asset)
	fromFill := synthTransfer(t, fill[1:], earlier.Owner, earlier.Nonce, nil, asset)
	// Put a separate swap before the input whose history is excluded.
	both := slices.Concat([]byte{coinRecordVersion, 1, 2}, trade[1:], make([]byte, 8+4*64), payment(received)[3:])
	for _, tc := range []struct {
		name  string
		raw   []byte
		reset recLeaf
		want  bool
	}{
		{"paying leaf", payment(received), paying, true},
		{"earlier payment after trade", payment(received), earlier, false},
		{"earlier payment after fill", payment(fromFill), earlier, false},
		{"fill paid directly", payment(fill), taker, false},
		{"independent input", both, earlier, true},
		{"new trade", synthTransfer(t, received[1:], paying.Owner, paying.Nonce, nil, asset, other), earlier, true},
	} {
		own, named, swapped, err := inspectRecordExcluding(tc.raw, func(l recLeaf) bool { return l == tc.reset })
		if err != nil || !named || own != paying || swapped != tc.want {
			t.Errorf("%s: leaf = %+v, named = %v, swapped = %v, err = %v", tc.name, own, named, swapped, err)
		}
	}
	raw := payment(received)
	for _, bad := range [][]byte{raw[:len(raw)-1], append(raw, 0), payment(received[:len(received)-1])} {
		if _, _, _, err := inspectRecordExcluding(bad, func(l recLeaf) bool { return l == earlier }); err != errRecord {
			t.Errorf("damaged record: err = %v", err)
		}
	}
}

// Every vector is read as the arca library reads it: the owner and nonce
// the library's own CoinRecord::owner names (at 1bc38878d2, the version on
// the server, and at master, as the fixture records), for boards and
// accumulator slots too. A fill's leaf credited to its maker, or its rest,
// names its nonce alone here (the library takes its key from the order's
// terms). The fixture holds records real wallets made and records built for
// the tags those lack, each kept only if the library's reader accepts it.
func TestOwnLeafOfRealRecords(t *testing.T) {
	seen := map[string]int{}
	for _, r := range realRecords(t) {
		raw, _ := hex.DecodeString(r.Record)
		l, named, err := ownLeaf(raw)
		switch {
		case err != nil:
			t.Errorf("%s (%s): %v", r.Name, r.Kind, err)
		case !named || l.Nonce != r.Nonce:
			t.Errorf("%s (%s): nonce %q, the library's %s", r.Name, r.Kind, l.Nonce, r.Nonce)
		case l.Owner != r.Owner && !(r.Kind == "fill" && l.Owner == ""):
			t.Errorf("%s (%s): owner %q, the library's %s", r.Name, r.Kind, l.Owner, r.Owner)
		}
		seen[r.Kind]++
	}
	t.Logf("read %v", seen)
	// The history is skipped by structure: the transfer whose input is
	// another transfer names its own leaf, not its input's.
	raw := realOf(t, "transfer", 1863)
	in := &recReader{b: raw, pos: 3}
	inner, tag, _, err := in.record(1)
	if err != nil || tag != 1 || inner == nil {
		t.Fatalf("the input transfer: %v %d", err, tag)
	}
	own, _, _ := ownLeaf(raw)
	if !strings.Contains(hex.EncodeToString(raw), inner.Owner+inner.Nonce) || own == *inner {
		t.Fatal("the fixture does not carry its input's leaf ahead of its own")
	}
	// Truncated, extended or of an unknown version: not read.
	for _, bad := range [][]byte{raw[:len(raw)-1], append(append([]byte{}, raw...), 0), append([]byte{3}, raw[1:]...)} {
		if _, _, err := ownLeaf(bad); err == nil {
			t.Error("a damaged record was read")
		}
	}
}

// A payer's bytes outside the leaf (an output's script) never name the
// coin's owner.
func TestOwnLeafIgnoresOutputs(t *testing.T) {
	owner, nonce, other := randHex(32), randHex(32), randHex(64)
	o, _ := hex.DecodeString(other)
	raw, _ := hex.DecodeString(synthRecord(t, nil, owner, nonce, o))
	l, ok, err := ownLeaf(raw)
	if err != nil || !ok || l.Owner != owner || l.Nonce != nonce {
		t.Fatalf("%v %v %+v", err, ok, l)
	}
}
