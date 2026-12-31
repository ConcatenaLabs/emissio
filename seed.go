package main

import (
	"database/sql"
	"log"
	"time"
)

// Program constants. Amounts are whole SEQ.
const (
	programPool    int64   = 32_285_714
	launchPriceUSD float64 = 0.175

	// Security awards. securityReserve is the share of the pool set aside
	// for security awards; securityMax is the ceiling for one exceptional
	// finding, and the upper bound the admin review form accepts.
	securityReserve int64 = 16_000_000
	securityMax     int64 = 1_500_000

	// Fingerprint of the team key that encrypted reports are addressed to.
	// The public key is static/security-pgp.asc; the private key never
	// touches the server.
	securityPGPFingerprint = "175E 5689 7EFA 18DF 9D6A  E5BD 8A92 51CD 2A22 27AF"
)

// Security reward tiers (whole SEQ), shown on the security page and used as
// defaults in the admin review form.
var securityTiers = []struct {
	Name   string
	Reward int64
	Desc   string
}{
	{"Low", 1_000, "A reproducible defect in shipped code with a demonstrated security consequence, however small: a crash any peer can trigger on one node, an RPC or wallet path that leaks something it should not, a fee-asset or blinding edge case that loses testnet funds under a specific sequence. Documentation errors, UI problems, missing headers, version disclosure and theoretical concerns are not security findings; report those as a bug instead."},
	{"Medium", 6_000, "A contained vulnerability with a working reproduction: remote denial of service against a single node, an authentication or authorization weakness in an RPC or web surface, a wallet bug that loses funds under conditions a normal user can hit."},
	{"High", 30_000, "Serious vulnerabilities: remote crash of many nodes, theft of funds requiring user interaction, breaking the opt-in confidentiality of a blinded transaction."},
	{"Critical", 150_000, "Network-level vulnerabilities: consensus splits, silent inflation of any asset, theft of funds without user interaction. A working proof of concept is expected at this tier."},
}

type seedTask struct {
	slug, title, category, body string
	surface, check              string
	reward, cap                 int64
	needsTxid                   bool
	sort                        int64
	// needs are the tasks this one builds on: their result, or what doing
	// them sets up. The task page lists every task after all of its needs.
	needs []string
	// inactive seeds the task switched off, for an admin to switch on in the
	// task editor once what its check reads is live on the server.
	inactive bool
}

// stages are the task page's path, in the order a tester follows it, each
// going from easiest to hardest. A task's category names its stage; the
// front page, the task page and the dashboard all group by it. A task an
// admin files under any other category is shown last, under Other tasks.
var stages = []struct{ Key, Name string }{
	{"webwallet", "Web wallet"},
	{"staking", "Staking"},
	{"core", "Sequentia Core"},
	{"assets", "Assets"},
	{"fees", "Fees"},
	{"bridge", "Bridge"},
	{"infrastructure", "Infrastructure"},
}

// stageOf is the key of the stage a category names, or "other".
func stageOf(category string) string {
	for _, s := range stages {
		if s.Name == category {
			return s.Key
		}
	}
	return "other"
}

// stageName is a stage's heading.
func stageName(key string) string {
	for _, s := range stages {
		if s.Key == key {
			return s.Name
		}
	}
	return "Other tasks"
}

// retiredTasks are seeded tasks that reseed-tasks deactivates: the products
// they need are not part of the public testnet, or the bug page took the
// task's place.
var retiredTasks = []string{"seqdex-swap", "cross-chain-swap", "lightning-swap", "report-bug"}

// surfaces are the public testnet's surfaces. A task belongs to the surface
// the tester does it on, which its page shows as a label. Emissio is not one of them: every task is submitted
// here, and the ones in which Emissio's own wallet pays or is paid are done
// in a wallet or on the explorer like any other.
var surfaces = []struct{ Key, Name string }{
	{"core", "Sequentia Core"},
	{"explorer", "Block explorer"},
	{"faucet", "Faucet"},
	{"compages", "Compages bridge"},
	{"pools", "Staking pools"},
	{"webwallet", "Web wallet"},
}

func surfaceTitle(key string) string {
	for _, s := range surfaces {
		if s.Key == key {
			return s.Name
		}
	}
	return key
}

var seedTasks = []seedTask{
	{
		slug: "link-web-wallet", title: "Link your web wallet", category: "Web wallet", surface: "webwallet", check: "wallet-link",
		reward: 10, cap: 5000, needsTxid: false, sort: 10,
		body: `Open the web wallet at sequentiatestnet.com/wallet/, make a wallet, and link it to this account with a signed message.

The web wallet holds BTC and every Sequentia asset side by side under one twelve-word phrase. A signature proves the wallet is yours without moving anything.

- In the web wallet, write down the twelve words it shows you, and keep them safe: they are the wallet.
- Keep the web wallet open in another tab of this browser, press Connect your web wallet below, and approve in the wallet. That is all.
- Or by hand: in the web wallet, open More, then Sign. Leave the address as it is (it is your receive address), type exactly Emissio {CODE} as the message, and press Sign. Copy the signature, copy your receive code from Receive, and paste both in the notes below.

The check is automatic: the signature must be by the key of your receive address. A wallet links to one account only. The web wallet tasks below build on this link.`,
	},
	{
		slug: "web-wallet-pay", title: "Pay Emissio from your web wallet", category: "Web wallet", surface: "webwallet", check: "arca-pay-code",
		reward: 15, cap: 3000, needsTxid: false, sort: 20, needs: []string{"link-web-wallet"},
		body: `Pay a receive code: the way web wallets pay each other in seconds.

- Press the button below: Emissio makes a receive code of its own for your account.
- In the web wallet, open Send, paste the code as the recipient, pick any asset you hold and any amount, and send.
- Submit the task once the wallet says it is sent.

The check is automatic: the code is yours alone, so a payment reaching it is known to come from you. Emissio reads its wallet every few minutes.`,
	},
	{
		slug: "web-wallet-roundtrip", title: "Receive from Emissio and send back what arrived", category: "Web wallet", surface: "webwallet", check: "arca-roundtrip",
		reward: 25, cap: 2000, needsTxid: false, sort: 30, needs: []string{"link-web-wallet"},
		body: `Emissio pays your receive code an amount it does not tell you. Send it back.

- In the web wallet, open Receive and copy your receive code. Paste it below and ask Emissio to pay you.
- Watch the payment arrive: the Balance and History tabs show which asset and how much.
- Send that amount of that asset back to the receive code Emissio shows below, then submit the task. Every payment has a small fee, which comes out of what you hold: if the wallet says you can send a little less than what arrived, or Max fills in a little less, send that. Emissio accepts it.

The check is automatic: only a wallet that received the payment knows what to send back.`,
	},
	{
		slug: "web-wallet-btc", title: "Pay Emissio in BTC", category: "Web wallet", surface: "webwallet", check: "arca-pay-btc",
		reward: 20, cap: 2000, needsTxid: false, sort: 70, needs: []string{"link-web-wallet"},
		body: `The web wallet holds Bitcoin (BTC) beside every Sequentia asset, and pays it in seconds to another wallet's receive code.

- Get some testnet4 BTC into the web wallet: open Swap to trade any test asset from the wallet's faucet card for BTC, or send testnet4 BTC to your Receive code from another Bitcoin testnet4 wallet or faucet.
- Press the button below for Emissio's receive code for your account.
- In Send, paste it as the recipient, choose BTC, and send any amount.
- Submit the task once it is sent.

The check is automatic: the BTC part of the code is your account's alone.`,
	},
	{
		slug: "web-wallet-invoice", title: "Get paid an invoice by Emissio", category: "Web wallet", surface: "webwallet", check: "arca-invoice",
		reward: 20, cap: 1000, needsTxid: false, sort: 60, needs: []string{"link-web-wallet"},
		body: `Ask Emissio to pay an invoice from your linked web wallet, then send the payment back.

- In Receive, choose BTC or a Sequentia asset and enter an amount within the limits below. Wait for the invoice to appear and copy the whole receive code.
- Paste the code below and keep your wallet open until the payment arrives.
- In Send, return what arrived in the same asset to Emissio's code below. A small allowance covers fees. Submit once Emissio sees the return.`,
	},
	{
		slug: "web-wallet-swap", title: "Swap, then pay Emissio in what you got", category: "Web wallet", surface: "webwallet", check: "arca-swap",
		reward: 25, cap: 2000, needsTxid: false, sort: 40, needs: []string{"link-web-wallet"},
		body: `Trade one asset for another in the web wallet, then use what you got.

- Open Swap and choose an asset other than tSEQ to receive. Enter an amount, then press Review and Trade.
- Press the button below for Emissio's receive code for your account.
- In Send, pay that code an amount of the asset you got that ends in your proof decimals, for example 1.{PROOF}.
- Submit the task once it is sent.

Emissio checks your proof decimals and the coin's history. If the faucet offers that asset, the history must show a swap. Sending coins straight from the faucet does not count.`,
	},
	{
		slug: "web-wallet-name", title: "Get paid at your payment name", category: "Web wallet", surface: "webwallet", check: "arca-name",
		reward: 20, cap: 1000, needsTxid: false, sort: 50, needs: []string{"link-web-wallet"},
		body: `A payment name lets other wallets pay you at name@sequentiatestnet.com, in any amount they choose. Choose one, let Emissio pay you at it, and send back what arrived.

- In the web wallet, open Receive, press Choose a name under Your payment name, and save a name.
- Keep the web wallet open: a name is paid while its wallet is open. Type the name below and ask Emissio to pay you. Emissio does not say how much.
- Watch the payment arrive: Balance and History show which asset and how much.
- Send that amount of that asset back to the receive code Emissio shows below, then submit the task. Every payment has a small fee, which comes out of what you hold: if the wallet says you can send a little less than what arrived, or Max fills in a little less, send that. Emissio accepts it.

The check is automatic: only the wallet that holds the name knows what Emissio sent.`,
	},
	{
		slug: "first-transaction", title: "Make your first testnet transaction", category: "Sequentia Core", surface: "core", check: "first-transaction",
		reward: 10, cap: 5000, needsTxid: true, sort: 220, needs: []string{"install-release"},
		body: `Claim tSEQ from the faucet with the Sequentia Core you installed, and send an amount that proves the transaction is yours.

- Start Sequentia Core (the previous task installs it from sequentiatestnet.com/download/core/). It connects to the testnet on its own; let it sync.
- In the wallet, choose Receive and create an address (it starts with tb1). From a node, sequentia-cli getnewaddress does the same.
- Claim tSEQ at sequentiatestnet.com/faucet/ to that address.
- Send exactly 1.{PROOF} tSEQ to another address. A second address of your own is fine. The eight decimals are your proof decimals: they are how we know the transaction is yours, and every transaction you submit for any task must carry them in one of its outputs. Pay the fee on top: a wallet told to take the fee out of the amount sends a little less, and the decimals no longer match.
- Sequentia has an open fee market, so a transaction names the asset its fee is paid in. The desktop wallet asks on the send screen; from a node, sequentia-cli -named sendtoaddress address=<address> amount=1.{PROOF} fee_asset_label=tSEQ.
- Once it has confirmed, about a minute later, submit the txid of your send, not the faucet's payment to you. You find it in the wallet's transaction list, and at sequentiatestnet.com/explorer/.

The check is automatic: a confirmed transaction with your proof decimals is credited on the spot.`,
	},
	{
		slug: "anchor-lookup", title: "Find the Bitcoin anchor of your transaction", category: "Sequentia Core", surface: "explorer", check: "anchor-lookup",
		reward: 10, cap: 3000, needsTxid: true, sort: 230, needs: []string{"first-transaction"},
		body: `Every Sequentia block commits to a Bitcoin testnet4 block header, and Sequentia reorganises whenever Bitcoin does. Trace that link for one of your own transactions.

- Take a confirmed transaction with an output of 1.{PROOF} tSEQ (your first-transaction send qualifies).
- Open it in the explorer at sequentiatestnet.com/explorer/ and go to the block that contains it. The block page shows the Bitcoin testnet4 block it anchors to, with its hash; the block number links to that Bitcoin block.
- Submit the txid, and in the notes paste the anchored Bitcoin block's hash: 64 hexadecimal characters, starting with zeros. Not the block number, and not the hash of the Sequentia block.

The hash in your notes is compared with the anchor recorded for that block. If the explorer makes this hard to find, file a bug report: that is exactly the feedback the testnet is for.`,
	},
	{
		slug: "faucet-consolidate", title: "Combine two coins in one transaction", category: "Sequentia Core", surface: "faucet", check: "faucet-consolidate",
		reward: 15, cap: 2000, needsTxid: true, sort: 240, needs: []string{"first-transaction"},
		body: `Spend two coins together in one transaction. One tSEQ faucet claim is enough.

- If you need coins, claim tSEQ at sequentiatestnet.com/faucet/ once. The faucet limits claims to once per wallet and once per day per IP.
- Send part of that coin to yourself as two separate outputs. Leave enough in them for an output of 1.{PROOF} tSEQ plus fees, and wait for confirmation. Existing change or coins received from a trade or another asset payout also count; they need not be untouched faucet payments.
- In Sequentia Core, use coin control to select two distinct unspent coins and spend them together in one transaction. From a node, name both outpoints as inputs of walletcreatefundedpsbt. Make a transparent output exactly 1.{PROOF} tSEQ, paying fees on top; return the rest to yourself as change.
- Once the transaction spending both coins has confirmed, submit its txid, not the earlier transaction that split your coin.

The automatic check requires at least two distinct input outpoints and a transparent output ending in your proof decimals (in any asset). It does not require separate faucet payouts or check where the coins came from.`,
	},
	{
		slug: "issue-asset", title: "Issue your own asset", category: "Assets", surface: "core", check: "issue-asset",
		reward: 20, cap: 2500, needsTxid: true, sort: 310, needs: []string{"first-transaction"},
		body: `Issue a new asset on the Sequentia testnet.

On Sequentia, anyone can issue an asset, and every issued asset has equal standing on the chain. Issue one of your own: a point system, a voucher, a test stablecoin, anything.

- Issue the asset from the desktop wallet, or with the issueasset RPC on your node, with an amount that ends in your proof decimals: for example 1000.{PROOF}. Ask for a reissuance token as well: the next task uses it.
- Once it has confirmed, submit the issuance txid. In the notes, tell us what the asset is meant to be, if you like.

The check is automatic: a new issuance with your proof decimals on the issued amount.`,
	},
	{
		slug: "reissue-asset", title: "Reissue an asset you created", category: "Assets", surface: "core", check: "reissue-asset",
		reward: 20, cap: 1000, needsTxid: true, sort: 320, needs: []string{"issue-asset"},
		body: `Increase the supply of an asset you issued, using its reissuance token.

- Take the asset you issued in the previous task; the reissuance is matched against that issuance.
- Reissue an amount ending in your proof decimals, for example 500.{PROOF}, from the desktop wallet or with the reissueasset RPC.
- Once it has confirmed, submit the reissuance txid.

The check is automatic: a reissuance, with your proof decimals, of an asset whose issuance you submitted.`,
	},
	{
		slug: "burn-asset", title: "Burn part of an asset you issued", category: "Assets", surface: "core", check: "burn-asset",
		reward: 15, cap: 1000, needsTxid: true, sort: 330, needs: []string{"issue-asset"},
		body: `Destroy part of the supply of your own asset, provably and for good.

A burn sends an amount to an output nobody can ever spend, and the explorer counts it out of the asset's supply.

- Burn an amount of the asset you issued that ends in your proof decimals, for example 1.{PROOF}, with the destroyamount RPC on your node.
- Look the asset up in the explorer and check that its supply went down by that amount. If it did not, file a bug report.
- Once it has confirmed, submit the txid of the burn.

The check is automatic: a burn of an asset your account issued, of an amount ending in your proof decimals.`,
	},
	{
		slug: "any-asset-fee", title: "Pay a fee in an asset other than tSEQ", category: "Fees", surface: "core", check: "any-asset-fee",
		reward: 15, cap: 2500, needsTxid: true, sort: 420, needs: []string{"fee-whitelist"},
		body: `Send a transaction whose fee is paid in an issued asset instead of tSEQ.

Sequentia has an open fee market: fees can be paid in any accepted asset, and tSEQ has no special status beyond staking. Claim USDX, GOLD or another asset from the faucet, then send a transaction and choose that asset as the fee asset.

Your node pays a fee only in an asset on its own fee list (sequentia-cli getfeeexchangerates shows it). If the asset you want to pay in is not on it, put it there first: the task "List an asset for fees on your node" shows how.

- In the desktop wallet the fee asset is a choice on the send screen; from a node, pass fee_asset_label to sendtoaddress.
- Make one output an amount ending in your proof decimals, for example 1.{PROOF} of whatever you send.
- Once it has confirmed, submit the txid.

The check is automatic: the proof decimals, and a fee output in an asset other than tSEQ.`,
	},
	{
		slug: "multi-asset-send", title: "Send two assets in one transaction", category: "Sequentia Core", surface: "core", check: "multi-asset-send",
		reward: 15, cap: 2000, needsTxid: true, sort: 250, needs: []string{"first-transaction"},
		body: `Send two different assets to another address in a single transaction.

- Hold at least two assets, for example tSEQ and USDX from the faucet, or an asset you issued.
- In the desktop wallet, add a second recipient and choose a different asset for it; from a node, sendmany with an assets argument does the same. Make one of the amounts end in your proof decimals, for example 1.{PROOF}.
- Once it has confirmed, submit the txid.

The check is automatic: outputs in two assets, and your proof decimals.`,
	},
	{
		slug: "confidential-tx", title: "Send an opt-in confidential transaction", category: "Sequentia Core", surface: "core", check: "confidential-tx",
		reward: 15, cap: 2000, needsTxid: true, sort: 260, needs: []string{"first-transaction"},
		body: `Sequentia is transparent by default, and confidentiality is opt-in. Generate a confidential address (it starts with tsqb) and send funds to it, so the amount is blinded on-chain.

- Generate a confidential address, for example with getnewaddress "" blech32 on your node.
- In one transaction, send any amount to the confidential address and 1.{PROOF} tSEQ to a transparent address of yours. The blinded output hides its amount, so the proof decimals ride on a transparent one.
- Once it has confirmed, submit the txid.

The check is automatic: a blinded output, and your proof decimals.`,
	},
	{
		slug: "emissio-return", title: "Return a payment to Emissio", category: "Fees", surface: "core", check: "emissio-return",
		reward: 25, cap: 1000, needsTxid: true, sort: 430, needs: []string{"fee-whitelist", "first-transaction"},
		body: `Emissio pays you, and you pay it back exactly, with the fee in the asset you return.

Emissio holds a testnet wallet of its own. Ask it for a payment below: it sends an amount nobody can predict, of whichever asset it picks, to a transparent address of yours (tb1). Then return it.

- Give Emissio a tb1 address of your wallet and wait for the payment to arrive.
- Send exactly the amount you received, of the same asset, back to Emissio's address shown below, in a transaction that spends the coin Emissio sent you. In Sequentia Core, coin control selects it.
- Pay the fee in that same asset. You will need a little more of it than Emissio sent: the faucet hands out every asset Emissio pays in. Your node pays a fee only in an asset on its own fee list (sequentia-cli getfeeexchangerates shows it). If that asset is not on it, put it there first, as the task "List an asset for fees on your node" shows.
- Once it has confirmed, submit the txid below.

The check is automatic: the transaction spends Emissio's payment, returns the exact amount of that asset, and pays its fee in it.`,
	},
	{
		slug: "emissio-unblind", title: "Receive a confidential payment and unblind it", category: "Sequentia Core", surface: "explorer", check: "emissio-unblind",
		reward: 25, cap: 1000, needsTxid: false, sort: 270, needs: []string{"first-transaction"},
		body: `Emissio pays you an amount that only you can see, and you prove you can see it.

A payment to a confidential address hides its amount from everyone except the holder of the address's blinding key. Your wallet unblinds it for you, and so can the explorer, when you give it the blinding data.

- Give Emissio a confidential address of yours (tsqb, from getnewaddress "" blech32) below.
- Once the payment arrives, read its amount in your wallet's transaction list.
- Open the payment in the explorer at sequentiatestnet.com/explorer/ with the blinding data your node gives (sequentia-cli gettransaction shows the amount blinders; the explorer unblinds a transaction from a link ending #blinded=...). Check that it shows the same amount.
- Submit the amount, or the explorer link that unblinds it, in the notes below.

The check is automatic. A wrong amount counts as a try; after five, ask for a new payment.`,
	},
	{
		slug: "fee-whitelist", title: "List an asset for fees on your node", category: "Fees", surface: "core", check: "whitelist-fee",
		reward: 25, cap: 1000, needsTxid: true, sort: 410, needs: []string{"first-transaction"},
		body: `Your node pays and relays fees only in the assets on its own fee list, and every block producer keeps a list of its own. No asset is the fee asset by default: an asset pays fees where it is listed, and only there. Put USDX on your node's list, at a value this task gives your account, and pay a fee in it.

A testnet node reads its fee list from the network's price server, so the list follows market prices: sequentia-cli getfeepriceserver shows "dynamic", and the address it reads. Writing the list yourself, as this task does, makes it static: the node stops reading the price server and keeps exactly the list you wrote until you change it.

- Claim USDX from the faucet at sequentiatestnet.com/faucet/.
- Look at your node's fee list: sequentia-cli getfeeexchangerates. Only an asset on it can pay a fee from this node; a send whose fee_asset_label names any other asset is refused, with the reason.
- Put USDX on the list at the rate for your account. setfeeexchangerates replaces the whole list, so repeat every asset the list already held that you want to keep, each at the rate it had: sequentia-cli setfeeexchangerates '{"<an asset already listed>": <its rate>, "USDX": {RATE_A}}'. An asset you leave out is no longer accepted, whichever it is. sequentia-cli getfeeassetinfo USDX now shows it listed and accepted at that rate, and getfeepriceserver shows "static".
- A rate is the value of one whole unit in reference units, times 100000000. Yours values USDX at {PRICE_A}, below the 1 the network's producers give it. A lower rate means your node values the asset less, so it pays more of it for the same fee.
- Send again with fee_rate=2 added: sequentia-cli -named sendtoaddress address=<an address of yours> amount=1.{PROOF} assetlabel=USDX fee_asset_label=USDX fee_rate=2. Hold well more USDX than you send, so the transaction keeps a change output: a wallet adds change too small to keep to the fee, and that fee no longer shows your rate. The fee rate is in reference atoms per vByte, and your node turns it into USDX at its own rate. A producer values the fee by its own list, never by yours, and includes the transaction.
- Once it has confirmed, submit the txid.
- Then let your node follow market prices again: sequentia-cli setfeepriceserver "http://sequentiatestnet.com/feewhitelist". The network's list replaces yours at once, and getfeepriceserver shows "dynamic" again.

The check is automatic: the USDX fee your node paid follows from the rate you listed and the transaction's size. It sees the fee, not your node, so it cannot tell how the rate came to be there.`,
	},
	{
		slug: "price-server", title: "Run the price server", category: "Fees", surface: "core", check: "price-server-fee",
		reward: 30, cap: 500, needsTxid: true, sort: 440, needs: []string{"fee-whitelist"},
		body: `A price server turns market prices into a fee list, by rules you choose, and publishes it; a node connected to it reads that list every minute, so the node's list is dynamic. A testnet node reads the network's price server. Run one of your own, price one asset by hand, connect your node to it, and pay a fee at that price.

- Get contrib/price-server/ from the Sequentia Core source (github.com/ConcatenaLabs/Sequentia), and copy config.example.json to config.json. The price server needs no login to your node: it never writes to a node.
- In source, add "mode": "except", "assets": ["USDX"], and set "manual_prices": {"USDX": {PRICE_B}}. The market feed prices every other asset, and you price USDX by hand, in reference units.
- Run python3 price_server.py --config config.json --once --dry-run. It logs how many assets it admits and the whole list it makes, by asset id. A rate is round(price × 100000000 × 10^(8 − decimals)), so yours for USDX, which has 8 decimals, is {RATE_B}: find it in the list.
- Start it and leave it running: python3 price_server.py --config config.json --ui-port 8090. It publishes its list at http://127.0.0.1:8090/feewhitelist, on this computer only, and its web page at http://127.0.0.1:8090/ shows every asset's decision and why. Its first list is ready once its first round is done.
- Connect your node to it: sequentia-cli setfeepriceserver "http://127.0.0.1:8090/feewhitelist". sequentia-cli getfeepriceserver shows it connected, "dynamic", and how many assets it read; getfeeassetinfo USDX shows your rate. The node keeps reading that address, across restarts, until you connect it elsewhere.
- Send 1.{PROOF} of any asset you hold with the fee in USDX: add fee_asset_label=USDX fee_rate=2 to sendtoaddress. Hold well more USDX than the fee, so the transaction keeps a USDX change output: a wallet adds change too small to keep to the fee, and that fee no longer shows your price.
- Once it has confirmed, submit the txid.
- Then connect your node back to the network's price server, unless you mean to keep running your own: sequentia-cli setfeepriceserver "http://sequentiatestnet.com/feewhitelist". A node whose price server stops keeps the last list it read.

The check is automatic: the USDX fee your node paid follows from your manual price. It sees the fee, not the server, so a rate set by hand at the same price passes too.`,
	},
	{
		slug: "bridge-in", title: "Bridge an asset into Sequentia with Compages", category: "Bridge", surface: "compages", check: "bridge-in",
		reward: 30, cap: 1000, needsTxid: true, sort: 510, needs: []string{"first-transaction"},
		body: `Lock an asset on Ethereum Sepolia or Solana devnet and receive the bridged asset on Sequentia. The bridge page also offers Bitcoin testnet4; that leg is not part of these tasks.

Compages, at sequentiatestnet.com/bridge/, locks the original in a vault and mints a Sequentia asset for it; later deposits of the same token reissue the same asset.

- Get some Sepolia ETH, or devnet SOL, from any public faucet for that network.
- On the bridge page, choose the asset and amount, and give a Sequentia address of yours as the destination. Wait for the bridged asset to be delivered.
- The delivery is made by the bridge, so it cannot carry your proof. Prove control instead: send some of the delivered coin to another address of yours, in a transaction that spends it, with one output ending in your proof decimals (for example 0.{PROOF}).
- Submit the txid of that send. In the notes, give the deposit: the Ethereum transaction hash (0x...), or the Solana deposit address the bridge gave you.

The check is automatic: the bridge's own records name the delivery for that deposit, and your transaction spends it with your proof decimals.`,
	},
	{
		slug: "bridge-both", title: "Bridge from the other source chain", category: "Bridge", surface: "compages", check: "bridge-both",
		reward: 30, cap: 500, needsTxid: true, sort: 520, needs: []string{"bridge-in"},
		body: `Bridge in from the chain your first bridge did not use: Solana devnet if you started on Sepolia, Sepolia if you started on Solana.

The two legs work differently: the Ethereum leg is a deposit into a vault contract from your browser wallet, and the Solana leg a transfer to a deposit address the bridge gives you. Each has its own ways to go wrong; tell us about any you meet.

- Follow the steps of the first bridge task on the other chain.
- Spend the delivered coin with an output ending in your proof decimals, and submit that txid with the deposit (hash or deposit address) in the notes.

The check is automatic, as for the first bridge, and also checks that this deposit came from the other chain.`,
	},
	{
		slug: "bridge-out", title: "Bridge an asset back out with Compages", category: "Bridge", surface: "compages", check: "bridge-out",
		reward: 40, cap: 500, needsTxid: true, sort: 530, needs: []string{"bridge-in"},
		body: `Return a bridged asset to its original chain.

The vault releases the original only after the return transaction's Bitcoin anchor is buried deep enough that a Bitcoin reorganisation cannot undo it. That wait is deliberate, and this task exercises it end to end.

- On sequentiatestnet.com/bridge/, create a redemption address bound to your Ethereum or Solana address.
- Send the bridged asset to that redemption address from your Sequentia wallet, with an amount ending in your proof decimals, for example 0.{PROOF}.
- Wait for the release on the source chain; the bridge page tracks it.
- Once it is released, submit the Sequentia txid of your return transaction. In the notes, say roughly how long the release took.

The check is automatic: the bridge's own records show your transaction at that redemption address, released.`,
	},
	{
		slug: "install-release", title: "Install the release and check its checksum", category: "Sequentia Core", surface: "core", check: "install-release",
		reward: 15, cap: 2000, needsTxid: false, sort: 210,
		body: `Download Sequentia Core, verify the file before you run it, and connect it to the network.

- Download the release for your system from sequentiatestnet.com/download/core/, and the SHA256SUMS file next to it.
- Compute the file's SHA-256 (sha256sum on Linux, Get-FileHash in PowerShell on Windows) and compare it with the line in SHA256SUMS that ends in that file's exact name. The list covers every download on the site, so search it: grep <file name> SHA256SUMS, or Select-String <file name> SHA256SUMS in PowerShell.
- Start the node with -uacomment=emissio-{CODE} (your account code) and -addnode=159.195.15.140:18444, and keep it running while you submit.
- In the notes, paste the checksum you computed.

Emissio checks the published checksum and the exact version your node announces. Use only your account code. Keep the node connected for at least 10 minutes with both synced headers and blocks within 32 blocks of the public tip. Emissio checks network and witness services, header requests and other protocol messages. The public node must receive more bytes from your node between two observations of the same connection. A reviewer checks addresses used by another account.`,
	},
	{
		slug: "own-bitcoin-node", title: "Validate anchors with your own Bitcoin node", category: "Infrastructure", surface: "core", check: "own-bitcoin-node",
		reward: 40, cap: 500, needsTxid: false, sort: 610, needs: []string{"install-release"}, inactive: true,
		body: `Every Sequentia block references a Bitcoin testnet4 block, and your node follows Bitcoin's reorganisations as they happen. A testnet node checks those anchors against a shared Bitcoin endpoint unless you give it one of its own. Give it yours.

- Install Bitcoin Core (bitcoincore.org) and run it with -testnet4 -uacomment=emissio-{CODE} -addnode=159.195.15.140:48333. Let it sync.
- Point Sequentia Core at it, in its configuration or on the command line: mainchainrpchost=127.0.0.1, mainchainrpcport=48332 and mainchainrpccookiefile=<your Bitcoin data directory>/testnet4/.cookie. Start it with -uacomment=emissio-{CODE} -addnode=159.195.15.140:18444 too, on the same machine or the same internet address.
- Check it: sequentia-cli getanchorstatus shows validateanchor true and anchorstatus ok.
- Keep both nodes synced and connected for at least 10 minutes. Each must announce only your code, WITNESS and either NETWORK or NETWORK_LIMITED.

Emissio checks for two consecutive Bitcoin observations, Sequentia header requests and other protocol messages, and 15 minutes without a call to the shared endpoint from your address. The public Sequentia node must see both synced headers and blocks within 32 blocks of its tip and receive more bytes from your node between two observations of the same connection. Different addresses or an address used by another account go to review. Emissio cannot see your settings. Paste getanchorstatus in the notes for help diagnosing problems.`,
	},
	{
		slug: "build-from-source", title: "Build Sequentia Core from source", category: "Infrastructure", surface: "core", check: "build-from-source",
		reward: 30, cap: 500, needsTxid: false, sort: 630, needs: []string{"install-release"},
		body: `Build the node on your own machine and submit your build notes for review.

- Before building github.com/ConcatenaLabs/Sequentia, open src/clientversion.cpp and change the client name from "Sequentia Core" to "Emissio-{CODE}" (your account code). Use only this account code. A user-agent comment alone does not qualify.
- Build sequentiad and sequentia-cli (the desktop wallet is optional) following the repository's build documentation.
- Run your build on the testnet with -addnode=159.195.15.140:18444 so it connects to the public node, and submit this task while it is running.
- In the notes, give your operating system and version, and anything in the build instructions that was wrong or missing.

Keep the node connected for at least 10 minutes with both synced headers and blocks within 32 blocks of the public tip. Emissio checks the client name, witness and network services, header requests and other protocol messages. The public node must receive more bytes from your node between two observations of the same connection. A reviewer checks your build notes and any shared address. The client name alone cannot prove a local build.`,
	},
	{
		slug: "run-node", title: "Run a full node for a week", category: "Infrastructure", surface: "core", check: "run-node",
		reward: 50, cap: 1000, needsTxid: false, sort: 620, needs: []string{"install-release"},
		body: `Run a Sequentia testnet full node continuously for seven days, and let the network see it.

Full-node sovereignty is a core Sequentia principle: block producers cannot force rule changes on nodes that validate everything themselves.

- Run a full node with -uacomment=emissio-{CODE} (your account code, which the node announces to its peers) and -addnode=159.195.15.140:18444 so it stays connected to the public node.
- Keep it running for a week. Every ten minutes Emissio counts synced peers announcing only your code, with witness and network services, header requests and other protocol messages. Both synced headers and blocks must be within 32 blocks of the public tip. Sightings count once the public node has received additional bytes from your node since the first observation of that connection.
- After seven days, submit this task.

Your sightings must span at least 6.5 days and cover at least 80% of the last week's ten-minute slots. If another account has used your latest node address, a reviewer decides.`,
	},
	{
		slug: "stake", title: "Stake tSEQ", category: "Staking", surface: "webwallet", check: "stake",
		reward: 40, cap: 500, needsTxid: true, sort: 110,
		body: `Lock a stake and register as a potential block producer.

Only the Sequence token can stake, and the minimum is 40,000 tSEQ, which one faucet claim covers. A staking output keeps its weight for as long as it is unspent; the lock only gates withdrawal.

- In the web wallet, open More, then Stake. Enter 40000.{PROOF} under Stake tSEQ (at least 40,000, ending in your proof decimals), press Review stake, and confirm. Keep the page open until it is sent.
- Or in Sequentia Core, open the Staking tab and create a staking output of 40000.{PROOF} tSEQ with the shortest lock the chain allows. From a node, registerstake does the same: pass it your staker public key (getnewaddress, then getaddressinfo) and the amount.
- Once it has confirmed, submit the txid of the staking output: the web wallet's History shows it, and so does Sequentia Core's transaction list.

The check is automatic: a staking output of at least 40,000 tSEQ carrying your proof decimals. The next tasks build on this stake.`,
	},
	{
		slug: "delegate-stake", title: "Delegate your stake to a staking pool", category: "Staking", surface: "pools", check: "delegate-stake",
		reward: 30, cap: 500, needsTxid: true, sort: 120, needs: []string{"stake"},
		body: `Lend your stake's block-signing rights to a pool without moving your coins.

A delegation is a separate record on the chain that points your staking output's key at a pool's signer. The coins never leave your wallet, the pool can never spend them, and you can re-point or withdraw the delegation at any time.

- Pick a pool on the board at sequentiatestnet.com/pools/. Read what it has committed to paying out.
- Delegate the stake from the previous task to that pool: in the web wallet, Stake lists the pools, so choose it and press Delegate; in Sequentia Core, its Staking tab; from a node, delegatestake. If you delegate a new amount instead, make it end in your proof decimals, for example 100.{PROOF}.
- Once it has confirmed, submit the txid of the delegation record. delegatestake answers with two ids: submit the one named txid, not authorization_txid. Check the board afterwards: your weight should appear under the pool.

The check is automatic: the record must name your stake's key (or the key of a new stake carrying your proof decimals in the same transaction) as its controller, and a pool on the board as its signer.`,
	},
	{
		slug: "redelegate", title: "Move your delegation to another pool", category: "Staking", surface: "pools", check: "redelegate",
		reward: 20, cap: 500, needsTxid: true, sort: 130, needs: []string{"delegate-stake"},
		body: `Change your mind about a pool, the way a delegator should be able to: unilaterally, at once, without touching the stake.

- Pick a different pool on sequentiatestnet.com/pools/.
- Delegate again to the new pool. The wallet spends your old delegation record and writes a new one; the staking output itself stays where it is.
- Once it has confirmed, submit the txid. Check the board: your weight should have moved.

The check is automatic: the transaction must spend your delegation record and create one naming another pool on the board.`,
	},
	{
		slug: "unbond-stake", title: "Unbond your stake", category: "Staking", surface: "core", check: "unbond-stake",
		reward: 25, cap: 500, needsTxid: true, sort: 140, needs: []string{"stake"},
		body: `Start withdrawing your stake.

A stake leaves in two steps: first it moves into an unbonding output of the same key, where it stops counting as weight, and only after the parent chain has moved on far enough can the coins be spent freely. Try it.

A stake can be unbonded only once its lock has passed: 43,200 blocks after it was bonded, which at the testnet's present pace is about a month. The wallet shows the exact block and an estimated date beside the stake (from a node, liststakeutxos). Bond early, and come back to this task.

- Once your stake's lock has passed, unbond it: in the web wallet, press Unbond beside it under Stake; in Sequentia Core, withdraw it from the Staking tab; from a node, withdrawstake does the same. If the wallet refuses or the lock has not passed, note the exact message: unclear errors here are worth a bug report.
- Once the unbonding transaction has confirmed, submit its txid.

The check is automatic: the transaction must spend the staking output of your stake task into an unbonding output of the same key.`,
	},
}

type seedComp struct {
	slug, title, body, prizes string
	closesInDays              int
}

var seedComps = []seedComp{
	{
		slug:         "artwork-2026",
		title:        "Sequentia community artwork",
		prizes:       "2000,750,250",
		closesInDays: 90,
		body: `Design a piece of artwork that captures what Sequentia is: a Bitcoin sidechain where every asset has equal standing, anchored to Bitcoin block by block.

What to submit

- One image (PNG or SVG preferred), plus optional variants.
- Host it anywhere public (an image host, a git repository, a portfolio page) and paste the link in your entry.
- Put your account code on the work or its page: a small caption in the image, the file name, or the page's description. An entry that does not carry the entrant's code is not judged.
- Original work only. You keep your copyright and grant Sequentia a license to use the artwork in community material.

Judging

Entries are judged by the Sequentia team on clarity, originality, and how well they reflect the project. Prizes go to first, second, and third place. Winners are announced on this page after the closing date.`,
	},
}

func seedDB(db *sql.DB) {
	var n int64
	if err := db.QueryRow("SELECT COUNT(*) FROM tasks").Scan(&n); err != nil {
		log.Fatalf("seed: %v", err)
	}
	if n == 0 {
		for _, t := range seedTasks {
			_, err := db.Exec(`INSERT INTO tasks (slug, title, category, body, surface, check_kind, reward, cap, needs_txid, active, sort)
				VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
				t.slug, t.title, t.category, t.body, t.surface, t.check, t.reward, t.cap, t.needsTxid, !t.inactive, t.sort)
			if err != nil {
				log.Fatalf("seed task %s: %v", t.slug, err)
			}
		}
		log.Printf("seeded %d tasks", len(seedTasks))
	}
	// Replace only the obsolete default copy; preserve edited task text.
	for _, t := range seedTasks {
		switch t.slug {
		case "web-wallet-invoice":
			if _, err := db.Exec("UPDATE tasks SET body = ? WHERE slug = ? AND body = ?", t.body, t.slug, oldInvoiceBody); err != nil {
				log.Fatalf("update invoice task: %v", err)
			}
		case "faucet-consolidate":
			if _, err := db.Exec("UPDATE tasks SET title = ?, body = ? WHERE slug = ? AND title = ? AND body = ?",
				t.title, t.body, t.slug, "Combine two faucet payments in one transaction", oldConsolidationBody); err != nil {
				log.Fatalf("update consolidation task: %v", err)
			}
		case "web-wallet-swap":
			if _, err := db.Exec("UPDATE tasks SET body = ? WHERE slug = ? AND body = ?", t.body, t.slug, oldSwapBody); err != nil {
				log.Fatalf("update swap task: %v", err)
			}
		}
	}
	// A database from before tasks named their surface and check gets them
	// for the seeded tasks it holds; copy, rewards and caps stay as they are.
	for _, t := range seedTasks {
		db.Exec("UPDATE tasks SET check_kind = ? WHERE slug = ? AND check_kind = ''", t.check, t.slug)
		db.Exec("UPDATE tasks SET surface = ? WHERE slug = ? AND surface = ''", t.surface, t.slug)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM competitions").Scan(&n); err != nil {
		log.Fatalf("seed: %v", err)
	}
	if n == 0 {
		for _, c := range seedComps {
			closes := time.Now().AddDate(0, 0, c.closesInDays).Unix()
			_, err := db.Exec("INSERT INTO competitions (slug, title, body, prizes, closes_at, status) VALUES (?,?,?,?,?,'open')",
				c.slug, c.title, c.body, c.prizes, closes)
			if err != nil {
				log.Fatalf("seed competition %s: %v", c.slug, err)
			}
		}
		log.Printf("seeded %d competitions", len(seedComps))
	}
}

// Previous default copy, used only to migrate unedited tasks.
const oldInvoiceBody = `A receive code with an amount also carries an invoice, which wallets on the Bitcoin network can pay too. Let Emissio pay yours.

- In the web wallet, open Receive, choose BTC or an asset, type an amount up to the most Emissio pays in it (shown below), wait a few seconds for the code to be drawn again with its invoice, and copy the whole code. An address, transparent or confidential, carries no invoice and does not work here.
- Paste it below and ask Emissio to pay. Keep the web wallet open while it pays.
- Submit the task once Emissio says it has paid.

The check is automatic: Emissio's own record of the payment.`

const oldConsolidationBody = `Claim tSEQ from the faucet twice, then spend both coins together.

The faucet pays tSEQ from a covenant that allows one payment at a time and a fresh claim only after a wait of about nine minutes, shared by everyone who claims, so the second claim takes patience. If the faucet refuses a claim, it says why and when to try again: note anything about that message that is unclear.

Both coins must be the faucet's own payments, untouched. A coin you have already spent, for this task or any other, comes back as change, and change does not count. Doing this task first is the easy way.

- Claim tSEQ at sequentiatestnet.com/faucet/ to an address of yours, and again later to another address of yours.
- Send both coins in one transaction: in Sequentia Core, use coin control to select exactly those two; from a node, name them as the inputs of walletcreatefundedpsbt. Make one output exactly 1.{PROOF} tSEQ, and the rest can return to you as change. A wrong first try spends the coins too, so check the inputs before you send.
- Once it has confirmed, submit the txid.

The check is automatic: the transaction must carry your proof decimals and spend coins from two faucet payments.`

const oldSwapBody = `Trade one asset for another in the web wallet, then use what you got.

- Open Swap, choose what you pay and what you receive, enter an amount, then press Review and Trade.
- Press the button below for Emissio's receive code for your account.
- In Send, pay that code an amount of the asset you got that ends in your proof decimals, for example 1.{PROOF}.
- Submit the task once it is sent.

The check is automatic: the payment must reach your code with your proof decimals, in an asset other than tSEQ.`
