package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test executable doubles as a read-only wallet, so these cases need
// neither Python nor a shell nor a running wallet.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "--datadir" && os.Args[3] == "receive" {
		fmt.Print(`{"request":"arca:01","details":{"owner":"test","owner_nonce":"nonce"}}`)
		os.Exit(0)
	}
	if len(os.Args) == 5 && os.Args[1] == "--datadir" && os.Args[3] == "lightning" && os.Args[4] == "payments" {
		raw, err := os.ReadFile(filepath.Join(os.Args[2], "payments.json"))
		if err != nil {
			os.Exit(1)
		}
		fmt.Print(string(raw))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestBegunInvoiceReconciliation(t *testing.T) {
	hash := strings.Repeat("a", 64)
	for _, tc := range []struct{ name, response, want string }{
		{"paid", `{"` + hash + `":{"invoice":"invoice","asset":"asset","amount":"42","state":"paid"}}`, "paid"},
		{"absent is not definitive", `{}`, "begun"},
		{"unreachable", "", "begun"},
		{"malformed", `[`, "begun"},
		{"refused", `{"error":{"message":"unreachable"}}`, "begun"},
		{"pending", `{"` + hash + `":{"invoice":"invoice","asset":"asset","amount":"42","state":"paying"}}`, "begun"},
		{"wrong hash", `{"` + strings.Repeat("b", 64) + `":{"invoice":"invoice","asset":"asset","amount":"42","state":"paid"}}`, "begun"},
		{"wrong amount", `{"` + hash + `":{"invoice":"invoice","asset":"asset","amount":"43","state":"paid"}}`, "begun"},
		{"wrong destination", `{"` + hash + `":{"invoice":"another","asset":"asset","amount":"42","state":"paid"}}`, "begun"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, _, _ := newTestServer(t)
			uid, err := createUser(app.db, "reconcile@example.com", "x", "abc", "")
			if err != nil {
				t.Fatal(err)
			}
			r, err := app.db.Exec(`INSERT INTO arca_sends(user_id,purpose,target,asset,atoms,state,created_at) VALUES (?,'invoice','','',0,'reserved',?)`, uid, now())
			if err != nil {
				t.Fatal(err)
			}
			id, _ := r.LastInsertId()
			if err := app.beginInvoicePayment(&paySlot{id: id}, "invoice", hash, "asset", 42); err != nil {
				t.Fatal(err)
			}
			app.cfg.ArcaBin, err = os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			app.cfg.ArcaDatadir = t.TempDir()
			if tc.response != "" {
				if err := os.WriteFile(filepath.Join(app.cfg.ArcaDatadir, "payments.json"), []byte(tc.response), 0600); err != nil {
					t.Fatal(err)
				}
			}
			app.reconcileBegunInvoice(id)
			app.reconcileBegunInvoice(id) // repeated reconciliation never makes another row
			var state, ref string
			if err := app.db.QueryRow(`SELECT state,ref FROM arca_sends WHERE id=?`, id).Scan(&state, &ref); err != nil {
				t.Fatal(err)
			}
			if state != tc.want {
				t.Fatalf("state %s, want %s", state, tc.want)
			}
			if ref != hash {
				t.Fatalf("ref %q", ref)
			}
			codes := app.codesOf(uid, "invoice", 0)
			if (state == "paid" && len(codes) != 1) || (state != "paid" && len(codes) != 0) {
				t.Fatalf("state %s, return codes %d", state, len(codes))
			}
			var count int
			app.db.QueryRow(`SELECT count(*) FROM arca_sends`).Scan(&count)
			if count != 1 {
				t.Fatalf("rows %d", count)
			}
		})
	}
}

func TestPaidInvoiceReferenceRejectsAmbiguity(t *testing.T) {
	hash := strings.Repeat("a", 64)
	record := invoicePaymentRecord{Invoice: "inv", Asset: "asset", Amount: "42", State: "paid"}
	for _, state := range []string{"requested", "paying", "failed", "returned", "unknown", ""} {
		p := record
		p.State = state
		if got := paidInvoiceReference(map[string]invoicePaymentRecord{hash: p}, "inv", "asset", 42); got != "" {
			t.Fatalf("state %q settled", state)
		}
	}
	if got := paidInvoiceReference(map[string]invoicePaymentRecord{hash: record, strings.Repeat("b", 64): record}, "inv", "asset", 42); got != "" {
		t.Fatal("ambiguous records settled")
	}
	if got := paidInvoiceReference(map[string]invoicePaymentRecord{"invalid": record}, "inv", "asset", 42); got != "" {
		t.Fatal("invalid reference settled")
	}
	if got := paidInvoiceReference(map[string]invoicePaymentRecord{hash: record}, "inv", "other", 42); got != "" {
		t.Fatal("wrong asset settled")
	}
}

func TestPeerMaximumHeightsAndRestartWording(t *testing.T) {
	now := time.Now()
	p := btcPeer{Services: []string{"NETWORK", "WITNESS"}, Subver: "/emissio-abc/", Conntime: now.Add(-time.Hour).Unix(), FirstHeight: 100, BestHeaders: 100, BestBlocks: 100, Listed: 2}
	// The collector does not retain first peer heights. Its maxima can pass
	// after syncing on this connection; claiming first-listing sync is wrong.
	if why, _ := btcPeerVerdict(p, "abc", now); why != "" {
		t.Fatal(why)
	}
	p.BestBlocks = 90
	if why, _ := btcPeerVerdict(p, "abc", now); !strings.Contains(why, "highest observed") {
		t.Fatal(why)
	}
	// A collection gap over five minutes resets Listed even for a long-lived
	// connection. Report the observation history, not a connection failure.
	p.BestBlocks = 100
	p.Listed = 1
	why, _ := btcPeerVerdict(p, "abc", now)
	if !strings.Contains(why, "server peer list history") || !strings.Contains(why, "Submit again in two minutes") || strings.Contains(why, "not on the same connection") {
		t.Fatal(why)
	}
}

func TestBegunInvoiceReconciliationRejectsReplayedReference(t *testing.T) {
	for _, secondAccount := range []bool{false, true} {
		t.Run(fmt.Sprintf("second_account=%t", secondAccount), func(t *testing.T) {
			app, _, _ := newTestServer(t)
			uid, err := createUser(app.db, "original@example.com", "x", "abc", "")
			if err != nil {
				t.Fatal(err)
			}
			hash := strings.Repeat("a", 64)
			original, err := app.db.Exec(`INSERT INTO arca_sends(user_id,purpose,target,asset,atoms,state,ref,created_at) VALUES (?,'invoice','invoice','asset',42,'paid',?,?)`, uid, hash, now()-600)
			if err != nil {
				t.Fatal(err)
			}
			originalID, err := original.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			if secondAccount {
				uid, err = createUser(app.db, "replay@example.com", "x", "def", "")
				if err != nil {
					t.Fatal(err)
				}
			}
			replay, err := app.db.Exec(`INSERT INTO arca_sends(user_id,purpose,target,asset,atoms,state,created_at) VALUES (?,'invoice','invoice','asset',42,'begun',?)`, uid, now())
			if err != nil {
				t.Fatal(err)
			}
			id, err := replay.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			app.cfg.ArcaBin, err = os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			app.cfg.ArcaDatadir = t.TempDir()
			response := `{"` + hash + `":{"invoice":"invoice","asset":"asset","amount":"42","state":"paid"}}`
			if err := os.WriteFile(filepath.Join(app.cfg.ArcaDatadir, "payments.json"), []byte(response), 0600); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				app.reconcileBegunInvoice(id)
				var state, ref string
				if err := app.db.QueryRow(`SELECT state,ref FROM arca_sends WHERE id=?`, id).Scan(&state, &ref); err != nil {
					t.Fatal(err)
				}
				if state != "begun" || ref != "" {
					t.Fatalf("replayed invoice: state=%q ref=%q", state, ref)
				}
			}
			var state, ref string
			if err := app.db.QueryRow(`SELECT state,ref FROM arca_sends WHERE id=?`, originalID).Scan(&state, &ref); err != nil {
				t.Fatal(err)
			}
			if state != "paid" || ref != hash {
				t.Fatalf("original payment changed: state=%q ref=%q", state, ref)
			}
		})
	}
}
