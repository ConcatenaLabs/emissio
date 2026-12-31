package main

// Proofs. A txid on its own proves that a transaction exists, not that the
// submitter made it. Every account therefore has a proof amount: eight
// decimals derived from its claim code, and a transaction counts as evidence
// only if one of its transparent outputs carries an amount ending in exactly
// those decimals. Any wallet can send an exact amount, so this needs no
// signing tools, and a stranger's transaction never matches by accident
// (one chance in a hundred million per output).
//
// On top of that, each task checks the property it is about, from the
// explorer's view of the transaction: the fee asset, the number of assets
// moved, a blinded output, an issuance or reissuance, a stake-sized output.
//
// Node tasks use sync heights and protocol traffic observed by the public
// node. The user agent identifies the claim but cannot prove a local build.

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	proofAtoms = 100_000_000 // atoms per whole unit; the proof lives in the fractional part
	minStake   = 40_000 * proofAtoms
	// The uptime task: a week of sightings at this cadence, this share of them present.
	uptimeDays       = 7
	uptimeSlot       = 10 * time.Minute
	uptimeMinPresent = 0.8
)

// proofTag derives the eight proof decimals from a claim code.
func proofTag(claimCode string) string {
	n, _ := strconv.ParseUint(claimCode, 16, 64)
	return fmt.Sprintf("%08d", n%proofAtoms)
}

// The explorer's view of a transaction, the parts the checks read.
type chainVout struct {
	Value           *int64 `json:"value"`
	Asset           string `json:"asset"`
	ValueCommitment string `json:"valuecommitment"`
	Type            string `json:"scriptpubkey_type"`
	Script          string `json:"scriptpubkey"`
	Address         string `json:"scriptpubkey_address"`
}
type chainVin struct {
	Txid       string     `json:"txid"`
	Vout       int        `json:"vout"`
	IsCoinbase bool       `json:"is_coinbase"`
	Prevout    *chainVout `json:"prevout"`
	Issuance   *issuance  `json:"issuance"`
}
type chainTx struct {
	Txid string      `json:"txid"`
	Vin  []chainVin  `json:"vin"`
	Vout []chainVout `json:"vout"`
	// The sizes the fee-list checks recompute a fee from.
	Weight        int64 `json:"weight"`
	DiscountVsize int64 `json:"discount_vsize"`
	Status        struct {
		Confirmed   bool   `json:"confirmed"`
		BlockHeight int64  `json:"block_height"`
		BlockHash   string `json:"block_hash"`
	} `json:"status"`
}

var proofClient = &http.Client{Timeout: 8 * time.Second}

// fetchTx returns the transaction, or a human note when it cannot.
func (a *App) fetchTx(txid string) (*chainTx, string) {
	if a.cfg.EsploraURL == "" {
		return nil, "no explorer configured; manual review"
	}
	resp, err := proofClient.Get(strings.TrimRight(a.cfg.EsploraURL, "/") + "/tx/" + strings.ToLower(txid))
	if err != nil {
		return nil, "explorer unreachable; manual review"
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, "txid NOT FOUND on the testnet"
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Sprintf("explorer returned HTTP %d; manual review", resp.StatusCode)
	}
	var tx chainTx
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&tx); err != nil {
		return nil, "explorer response unreadable; manual review"
	}
	return &tx, ""
}

// fetchJSON reads one explorer endpoint into out.
func (a *App) fetchJSON(path string, out any) error {
	resp, err := proofClient.Get(strings.TrimRight(a.cfg.EsploraURL, "/") + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

// proofOutput finds the transparent output carrying the proof decimals.
func proofOutput(tx *chainTx, tag string) (int, *chainVout) {
	want, _ := strconv.ParseInt(tag, 10, 64)
	for i := range tx.Vout {
		o := &tx.Vout[i]
		if o.Value == nil || o.Type == "fee" || o.Type == "op_return" {
			continue
		}
		if *o.Value%proofAtoms == want {
			return i, o
		}
	}
	return -1, nil
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12] + "…"
	}
	return s
}

var hashRe = regexp.MustCompile(`[0-9a-fA-F]{64}`)

// anchorCheck compares the Bitcoin block hash the user wrote in the notes
// with the anchor of the block that holds their transaction.
func (a *App) anchorCheck(tx *chainTx, notes string) (bool, string) {
	if !tx.Status.Confirmed {
		return false, "anchor unknown until the transaction confirms"
	}
	var block struct {
		Anchor json.RawMessage `json:"bitcoin_anchor"`
	}
	if err := a.fetchJSON("/block/"+tx.Status.BlockHash, &block); err != nil {
		return false, "block anchor unavailable"
	}
	anchor := strings.ToLower(string(block.Anchor))
	hashes := hashRe.FindAllString(notes, -1)
	for _, h := range hashes {
		if h != tx.Txid && strings.Contains(anchor, strings.ToLower(h)) {
			return true, "anchor hash in the notes matches the block's Bitcoin anchor (OK)"
		}
	}
	return false, "no hash in the notes matches the block's Bitcoin anchor" + anchorMissHint(tx, notes, hashes, block.Anchor)
}

// anchorMissHint names the near misses: the anchor's height instead of its
// hash, or a Sequentia hash instead of the Bitcoin one.
func anchorMissHint(tx *chainTx, notes string, hashes []string, raw json.RawMessage) string {
	var anchor struct {
		Height int64 `json:"height"`
	}
	json.Unmarshal(raw, &anchor)
	const where = ": open the block in the explorer and click the Bitcoin anchor's block number, which opens that Bitcoin block and shows its hash"
	for _, h := range hashes {
		switch strings.ToLower(h) {
		case strings.ToLower(tx.Status.BlockHash):
			return ". That is the hash of the Sequentia block; the task asks for the Bitcoin block it anchors to" + where
		case strings.ToLower(tx.Txid):
			if len(hashes) == 1 {
				return ". That is your transaction id; the notes need the Bitcoin block's hash" + where
			}
		}
	}
	if anchor.Height > 0 && regexp.MustCompile(`\b`+strconv.FormatInt(anchor.Height, 10)+`\b`).MatchString(notes) {
		return fmt.Sprintf(". %d is the anchor's height; the task asks for its hash", anchor.Height) + where
	}
	return ""
}

// ---- peers: the public node's view of who is connected ----

var (
	seqMinConn         = 10 * time.Minute
	seqSyncSlack int64 = 32
)

type peer struct {
	ID              int64            `json:"id"`
	Addr            string           `json:"addr"`
	Subver          string           `json:"subver"`
	Inbound         bool             `json:"inbound"`
	Conntime        int64            `json:"conntime"`
	StartingHeight  int64            `json:"startingheight"`
	SyncedHeaders   int64            `json:"synced_headers"`
	SyncedBlocks    int64            `json:"synced_blocks"`
	BytesRecv       int64            `json:"bytesrecv"`
	BytesSent       int64            `json:"bytessent"`
	BytesRecvPerMsg map[string]int64 `json:"bytesrecv_per_msg"`
	BytesSentPerMsg map[string]int64 `json:"bytessent_per_msg"`
	ServicesNames   []string         `json:"servicesnames"`
}

func (a *App) nodeOutput(method string) ([]byte, error) {
	if a.cfg.NodeCLI == "" || a.cfg.NodeDatadir == "" {
		return nil, fmt.Errorf("no node configured")
	}
	return exec.Command(a.cfg.NodeCLI, "-datadir="+a.cfg.NodeDatadir, method).Output()
}

func (a *App) tipHeight() (int64, error) {
	out, err := a.nodeOutput("getblockcount")
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
}

func (a *App) peers() ([]peer, error) {
	out, err := a.nodeOutput("getpeerinfo")
	if err != nil {
		return nil, err
	}
	var ps []peer
	if err := json.Unmarshal(out, &ps); err != nil {
		return nil, err
	}
	return ps, nil
}

func hasRequiredServices(names []string) bool {
	return slices.Contains(names, "WITNESS") && (slices.Contains(names, "NETWORK") || slices.Contains(names, "NETWORK_LIMITED"))
}

func seqPeerQuality(p peer, tip int64) (reason string, ok bool) {
	if !hasRequiredServices(p.ServicesNames) {
		return "your Sequentia peer must advertise WITNESS and either NETWORK or NETWORK_LIMITED", false
	}
	msgs := p.BytesRecvPerMsg
	if p.BytesRecv <= 0 || p.BytesSent <= 0 || msgs["getheaders"] <= 0 ||
		max(msgs["sendheaders"], msgs["sendcmpct"], msgs["feefilter"], msgs["getdata"]) <= 0 {
		return "waiting for Sequentia traffic in both directions, including getheaders and another protocol message beyond the handshake", false
	}
	// StartingHeight is self-reported once at connection time.
	if min(p.SyncedHeaders, p.SyncedBlocks) < max(0, tip-seqSyncSlack) {
		return fmt.Sprintf("your Sequentia peer's synced headers (%d) and blocks (%d) are behind the public tip (%d)", p.SyncedHeaders, p.SyncedBlocks, tip), false
	}
	return "", true
}

// seqPeersFor keeps each connection separate even when several announce the same code.
func (a *App) seqPeersFor(code string) ([]peer, int64, checkResult) {
	tip, err := a.tipHeight()
	if err != nil {
		return nil, 0, unavailable("public Sequentia node height unavailable (getblockcount)")
	}
	ps, err := a.peers()
	if err != nil {
		return nil, 0, unavailable("public Sequentia peer list unavailable")
	}
	var matches []peer
	var multiSubver string
	for _, p := range ps {
		codes := agentCodes(p.Subver)
		if !slices.Contains(codes, code) {
			continue
		}
		if len(codes) > 1 {
			if multiSubver == "" {
				multiSubver = p.Subver
			}
			continue
		}
		matches = append(matches, p)
	}
	if len(matches) == 0 && multiSubver != "" {
		return nil, 0, firmFail("your Sequentia node announces several account codes (%s). Announce only emissio-%s", multiSubver, code)
	}
	return matches, tip, pass("")
}

// A submission and a poll in the same second count as one observation.
func (a *App) observePeer(code string, p peer, at int64) error {
	_, err := a.db.Exec(`INSERT INTO peer_observations
		(code, peer_id, conntime, host, subver, first_seen, last_seen, polls,
		 first_bytes_recv, last_bytes_recv, first_bytes_sent, last_bytes_sent)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)
		ON CONFLICT(code, peer_id, conntime) DO UPDATE SET
			host = excluded.host, subver = excluded.subver,
			last_seen = excluded.last_seen, polls = polls + 1,
			last_bytes_recv = excluded.last_bytes_recv, last_bytes_sent = excluded.last_bytes_sent
		WHERE excluded.last_seen > last_seen`,
		code, p.ID, p.Conntime, peerHost(p.Addr), p.Subver, at, at, p.BytesRecv, p.BytesRecv, p.BytesSent, p.BytesSent)
	return err
}

func seqConnectionWait(p peer, now time.Time) string {
	if p.Conntime <= 0 || p.Conntime > now.Unix() {
		return "waiting for the Sequentia peer's connection time"
	}
	if up := now.Sub(time.Unix(p.Conntime, 0)); up < seqMinConn {
		return fmt.Sprintf("your Sequentia peer has been connected for %s. Keep it connected for at least %s", up.Round(time.Second), minutesUntil(seqMinConn))
	}
	return ""
}

func (a *App) seqPeerInboundGrowth(code string, p peer) (bool, error) {
	var grew bool
	err := a.db.QueryRow(`SELECT polls >= 2 AND last_bytes_recv > first_bytes_recv
		FROM peer_observations WHERE code = ? AND peer_id = ? AND conntime = ?`, code, p.ID, p.Conntime).Scan(&grew)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return grew, err
}

func (a *App) seqPeerSustained(code string, p peer, now time.Time) checkResult {
	if reason := seqConnectionWait(p, now); reason != "" {
		return wait("%s", reason)
	}
	live, err := a.seqPeerInboundGrowth(code, p)
	if err != nil {
		return unavailable("Sequentia peer observations unavailable")
	}
	if !live {
		return wait("Emissio needs two observations of the same Sequentia connection with more bytes received from your node. Keep your node running")
	}
	return pass("")
}

func (a *App) claimSeqHost(host string, userID int64, at int64) (owner int64, err error) {
	if _, err = a.db.Exec("INSERT OR IGNORE INTO seq_node_hosts (host, user_id, created_at) VALUES (?,?,?)", host, userID, at); err != nil {
		return 0, err
	}
	err = a.db.QueryRow("SELECT user_id FROM seq_node_hosts WHERE host = ?", host).Scan(&owner)
	return owner, err
}

func (a *App) seqHostVerdict(host string, userID int64, at int64) checkResult {
	if host == "" {
		return wait("waiting for a Sequentia peer with a known address")
	}
	owner, err := a.claimSeqHost(host, userID, at)
	if err != nil {
		return unavailable("Sequentia node address record unavailable")
	}
	if owner != userID {
		return review("a Sequentia node from %s has already been used for another account, so a reviewer decides", host)
	}
	return pass("")
}

// checkSustainedPeer checks only connections with the requested client name or version.
func (a *App) checkSustainedPeer(user *User, ps []peer, tip int64) checkResult {
	now := clock()
	code := strings.ToLower(user.ClaimCode)
	var pending, firstReview checkResult
	for _, p := range ps {
		if reason, ok := seqPeerQuality(p, tip); !ok {
			if pending.Note == "" {
				pending = wait("%s", reason)
			}
			continue
		}
		if err := a.observePeer(code, p, now.Unix()); err != nil {
			return unavailable("could not record the Sequentia peer observation")
		}
		if res := a.seqPeerSustained(code, p, now); res.Verdict != vPass {
			if res.Verdict != vWait {
				return res
			}
			pending = res
			continue
		}
		if res := a.seqHostVerdict(peerHost(p.Addr), user.ID, now.Unix()); res.Verdict != vPass {
			if res.Verdict == vWait {
				pending = res
			} else if firstReview.Note == "" {
				firstReview = res
			}
			continue
		}
		return pass("seen as synced peer %s announcing %s, connected for %s with live traffic", p.Addr, p.Subver, now.Sub(time.Unix(p.Conntime, 0)).Round(time.Second))
	}
	if firstReview.Note != "" {
		return firstReview
	}
	return pending
}

func builtClientName(subver, code string) bool {
	return strings.HasPrefix(strings.ToLower(subver), "/emissio-"+strings.ToLower(code)+":")
}

func (a *App) buildCheck(notes string, user *User) checkResult {
	if strings.TrimSpace(notes) == "" {
		return fail("include your operating system and version in the build notes")
	}
	code := strings.ToLower(user.ClaimCode)
	ps, tip, res := a.seqPeersFor(code)
	if res.Verdict != vPass {
		return res
	}
	if len(ps) == 0 {
		return wait("no connected peer announces Emissio-%s yet. Connect the rebuilt node to the public node", code)
	}
	var builds []peer
	for _, p := range ps {
		if builtClientName(p.Subver, code) {
			builds = append(builds, p)
		}
	}
	if len(builds) == 0 {
		return fail("seen as a peer announcing %s. Set the client name to Emissio-%s when building. A user-agent comment alone does not qualify", ps[0].Subver, code)
	}
	if res = a.checkSustainedPeer(user, builds, tip); res.Verdict != vPass {
		return res
	}
	return review("%s (automated peer checks passed, awaiting manual review of build notes)", res.Note)
}

func (a *App) recordSightings() {
	tip, err := a.tipHeight()
	if err != nil {
		return
	}
	ps, err := a.peers()
	if err != nil {
		return
	}
	at := now()
	for _, p := range ps {
		codes := agentCodes(p.Subver)
		if len(codes) != 1 {
			continue
		}
		if _, ok := seqPeerQuality(p, tip); !ok {
			continue
		}
		if err := a.observePeer(codes[0], p, at); err != nil {
			log.Printf("record peer observation: %v", err)
			continue
		}
		live, err := a.seqPeerInboundGrowth(codes[0], p)
		if err != nil {
			log.Printf("read peer observation: %v", err)
			continue
		}
		if !live {
			continue
		}
		if _, err := a.db.Exec("INSERT INTO peer_sightings (code, seen_at, host) VALUES (?, ?, ?)", codes[0], at, peerHost(p.Addr)); err != nil {
			log.Printf("record peer sighting: %v", err)
		}
	}
}

// startPeerPoller records sightings at the uptime cadence.
func (a *App) startPeerPoller() {
	if a.cfg.NodeCLI == "" || a.cfg.NodeDatadir == "" {
		return
	}
	go func() {
		a.recordSightings()
		for range time.Tick(uptimeSlot) {
			a.recordSightings()
		}
	}()
}

// uptimeCheck judges a week of sightings: the span from first to last, and
// how many of the ten-minute slots in the last seven days had one.
func (a *App) uptimeCheck(user *User, now time.Time) checkResult {
	if a.cfg.NodeCLI == "" || a.cfg.NodeDatadir == "" {
		return review("no public node configured; manual review")
	}
	code := strings.ToLower(user.ClaimCode)
	note := uptimeVerdict(a.db, code, now)
	if !strings.HasSuffix(note, "(OK)") {
		return wait("%s", note)
	}
	var host string
	if err := a.db.QueryRow(`SELECT host FROM peer_sightings WHERE code = ? AND host != ''
		ORDER BY seen_at DESC, rowid DESC LIMIT 1`, code).Scan(&host); err != nil {
		return unavailable("Sequentia peer address unavailable")
	}
	if res := a.seqHostVerdict(host, user.ID, now.Unix()); res.Verdict != vPass {
		return res
	}
	return pass("%s", note)
}

func uptimeVerdict(db *sql.DB, code string, now time.Time) string {
	since := now.Add(-uptimeDays * 24 * time.Hour).Unix()
	// Sightings from before the peer checks have no host and cannot establish uptime.
	rows, err := db.Query("SELECT seen_at FROM peer_sightings WHERE code = ? AND host != '' AND seen_at >= ? ORDER BY seen_at", code, since)
	if err != nil {
		return "sightings unavailable; manual review"
	}
	defer rows.Close()
	slots := map[int64]bool{}
	var first, last int64
	for rows.Next() {
		var t int64
		if rows.Scan(&t) != nil {
			continue
		}
		if first == 0 {
			first = t
		}
		last = t
		slots[t/int64(uptimeSlot.Seconds())] = true
	}
	if first == 0 {
		return "node never seen in a qualifying slot this week. Keep it synced with -uacomment=emissio-" + code + " and connected to the public node for a week"
	}
	total := int64(uptimeDays*24*time.Hour) / int64(uptimeSlot)
	present := float64(len(slots)) / float64(total)
	days := float64(last-first) / 86400
	verdict := "does NOT yet qualify"
	if days >= uptimeDays-0.5 && present >= uptimeMinPresent {
		verdict = "OK"
	}
	return fmt.Sprintf("node seen over %.1f days, present in %.0f%% of the last week's %d-minute slots (%s)",
		days, present*100, int(uptimeSlot.Minutes()), verdict)
}

// ---- competition entries and security reports ----

// normalizeURL makes two spellings of the same link compare equal.
func normalizeURL(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimRight(s, "/")
	if i := strings.Index(s, "://"); i >= 0 {
		rest := s[i+3:]
		host := rest
		if j := strings.IndexByte(rest, '/'); j >= 0 {
			host = rest[:j]
		}
		s = strings.ToLower(s[:i+3]+host) + rest[len(host):]
	}
	return s
}

// entryCheck looks for the account code where the entrant was told to put
// it: in the link itself, or in the text of the linked page. Work inside an
// image cannot be read here, which the note says, so the judges look.
func (a *App) entryCheck(entryURL, claimCode string) string {
	code := strings.ToLower(claimCode)
	if strings.Contains(strings.ToLower(entryURL), code) {
		return "account code is in the link (OK)"
	}
	req, err := http.NewRequest("GET", entryURL, nil)
	if err != nil {
		return "link unreadable"
	}
	req.Header.Set("User-Agent", "emissio-verifier/1.0 (sequentiatestnet.com)")
	resp, err := proofClient.Do(req)
	if err != nil {
		return "link unreachable; the judges check that the work carries the account code " + claimCode
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("link returned HTTP %d; the judges check that the work carries the account code %s", resp.StatusCode, claimCode)
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "text/") && !strings.Contains(ct, "json") && !strings.Contains(ct, "xml") {
		return "link is a file (" + strings.SplitN(ct, ";", 2)[0] + "); the judges check that the work itself carries the account code " + claimCode
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if strings.Contains(strings.ToLower(string(body)), code) {
		return "account code found on the linked page (OK)"
	}
	return "account code NOT found on the linked page; the judges check that the work itself carries the account code " + claimCode
}

// reportCheck binds a security report to its account: the first line must
// be the account code, inside the encrypted block when the report is
// encrypted, so a report that leaks or is decrypted later still names the
// account that sent it. It also flags a body identical to another account's,
// the cheap form of copying.
func (a *App) reportCheck(userID int64, body, claimCode string) string {
	trimmed := strings.TrimSpace(body)
	encrypted := strings.HasPrefix(trimmed, "-----BEGIN PGP MESSAGE-----")
	sum := sha256.Sum256([]byte(trimmed))
	digest := fmt.Sprintf("%x", sum[:])
	var dupID int64
	a.db.QueryRow("SELECT id FROM reports WHERE body_hash = ? AND user_id != ? ORDER BY id LIMIT 1", digest, userID).Scan(&dupID)
	var parts []string
	if encrypted {
		parts = append(parts, "encrypted: after decrypting, confirm the first line is the account code "+claimCode)
	} else {
		first := strings.TrimSpace(strings.SplitN(trimmed, "\n", 2)[0])
		if strings.EqualFold(first, claimCode) {
			parts = append(parts, "first line carries the account code (OK)")
		} else {
			parts = append(parts, "account code NOT on the first line")
		}
	}
	if dupID > 0 {
		parts = append(parts, fmt.Sprintf("IDENTICAL to report #%d from another account", dupID))
	}
	return strings.Join(parts, "; ")
}
