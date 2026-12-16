# Emissio

The Sequentia community rewards platform: contributors earn future mainnet Sequence tokens (SEQ)
for testnet work, competition wins and accepted security reports, and register the mainnet
address that receives their balance at launch.

A single Go binary with SQLite storage, no CGO. Server-rendered templates, no separate frontend
build. `README.md` documents the reward economics and the full feature set; this file covers the
mechanics of working on it.

Node and consensus conventions live in the
[`Sequentia`](https://github.com/ConcatenaLabs/Sequentia) repo.

## Build, test, run

```sh
go build .
go test ./...
EMISSIO_LISTEN=127.0.0.1:8095 EMISSIO_DB=/path/to/emissio.db ./emissio
```

`go test ./...` covers address validation, auth, email confirmation and reset, every task check's
verdicts, the submission and review lifecycle, bug reports and the wallet intake, prize and report
awards, the admin desk, registration limits, CSRF, double-credit protection, the reconciliation of
Emissio's wallet against its receive codes, and the Telegram verification bot against a stand-in Bot API.
`regtest_tasks_test.go`, `regtest_feelist_test.go`, `regtest_ownbitcoin_test.go` and `regtest_payout_test.go` need a regtest network and are skipped without
one; their headers say what they need. CI (`.github/workflows/tests.yml`) runs `go vet` and
`go test ./...` on every pull request and on `main`.

Configuration is environment only — see the table in `README.md`. Nothing is read from a config
file. Deployment uses `deploy/emissio.service` and `deploy/install-on-box.sh`; the server pulls
this repo from GitHub and builds there. Never edit source on the server.

Admin creation reads the password from stdin so it never reaches shell history:

```sh
echo 'the-password' | ./emissio createadmin you@example.com
```

After editing the seeded task copy in `seed.go`, refresh an existing database with
`./emissio reseed-tasks`; rewards, caps and active flags set by admins are left untouched, and
seeded tasks take the seed's place on the path (`sort`).

## The integrity model is the product

Emissio hands out something that will be worth money, so the anti-farming machinery is the part
that must not regress:

- **Every reward is a ledger entry and the balance is the sum of the ledger.** There is no
  mutable balance column to drift.
- **A credit lands inside the same transaction as the status change it follows**, and partial
  unique indexes on `(kind, ref_id)` are what make double credits impossible — one credit per
  submission, entry, report, verification and referral. One txid can only ever be evidence for one
  account, and a social account can vouch for exactly one Emissio account, ever: keyed on what
  the platform cannot change (Telegram's and X's numeric ids, Reddit's username). If you touch the
  credit paths, keep the guard in the schema rather than moving it into application code.
- **A submission's claim is one step.** Between the queries that an account's task and a txid
  are unclaimed and the insert, the evidence check waits on the explorer; `claimLocks`
  (`claimlock.go`) holds a lock per account-and-task and per txid across all three, so two
  submissions of one claim cannot both pass. The locks are in-process: one Emissio process per
  database, which is how it runs.
- **Referral qualification is checked automatically whenever a credit lands.** Both sides need a
  verified social platform and 50 SEQ each earned from tasks, competitions, security reports or
  positive admin adjustments; referral and pre-sale credits do not count toward that, and a
  referrer is capped at 20.
- **A verified platform is required to receive the launch payout, to earn referral rewards, and for
  an automatic credit of task evidence.** Passing evidence of an account without one waits, outside
  the reviewer's queue, and is credited when a verification is approved (`creditAwaiting`): an
  operator can vary a mailbox, a network address and a browser per account at no cost, but not an
  aged social account that vouches for one account ever. The tester loses nothing by verifying
  later, so onboarding is not blocked.
- **Mainnet payout addresses are validated with a full checksum check**, and the error messages
  deliberately distinguish testnet (`tb1`), confidential (`sqb1`), Liquid and legacy formats.
  Sequentia uses Bitcoin's seed phrases, derivation and address formats, so an audited Bitcoin
  wallet is a valid way to generate one.

- **The payout never holds a key and never pays.** A payout run (`payout.go`) lists each payable
  account under a key its wallet holds; the paying wallet pays the list elsewhere, and a
  reference is recorded only when the payment service's public status names exactly that list.
  A rehearsal (`EMISSIO_PAYOUT_NETWORK=testnet`) moves no balance; on mainnet a collected
  allocation is a `payout` ledger row, unique per payout row, and a returned one stays owed. An
  account is in one open run at a time and a wallet key is paid for one account only, both in
  the schema. No page names the payment service.

Manual ledger adjustments and revocations are always visible to the user, with the admin's reason.
Keep it that way.

- **A check decides whatever it can; the queue holds only what needs a person.** A failing
  check refuses at once, evidence that has not arrived waits for the poller in `waiting.go`,
  and a review verdict that is not "could not run" (`checkResult.Transient`) goes to the queue
  at once. Never route a check's failure to a reviewer.
- **A passing check credits through `autocredit.go`, and nothing else credits automatically**
  (a referral payment included).
  It reads the capped task's places, the hold, the account's verification and the uncleared
  shared signals inside the approval's transaction, so a hold, a link or a place taken while a
  check runs counts. No day's total holds a credit back: a person made to wait cannot be given the
  time back, a wrong credit can be revoked, so the desk raises an alarm instead. That boundary, the registration limits
  and the email gate are what stand between a farm and the ledger: a new automatic credit path
  goes through it, never around it. The database has one connection, so code inside that
  transaction queries through the transaction, never through `a.db` (it would deadlock).

## Vendored files

`static/shared/` is `seqdex-web`'s connector layer, vendored with a header line naming the source
commit. Never edit it here: change it in `seqdex-web`, vendor the files again from the new commit,
and update the hashes in `vendor_test.go`, which fails on any other difference.

## Naming

The network is **Sequentia**. The token is named **Sequence**, ticker SEQ (tSEQ on testnet).
Never write "the SEQ chain" or use SEQ to mean the network.

## Working in this repo

- **Repository is public.** Never commit keys, seeds, credentials, `.env` files or tokens. The
  Telegram bot token is supplied through a systemd drop-in on the server, not through the unit
  file in this repo. The SQLite database is gitignored.
- **Commit author:**
  `GracedEternalKingCabbageMan <151803062+GracedEternalKingCabbageMan@users.noreply.github.com>`
- **Always open a pull request, then merge it yourself immediately.** The PR exists so the change
  and its reasoning are recorded, not because anyone is waiting to review it. There is no review
  process. If you are ever told to leave one specific PR open, that applies to that PR only and
  never becomes the default.
- PRs go against `main`, which is the remote default.

<!-- BEGIN SHARED AGENT CONVENTIONS: identical in every Sequentia repo. Change it in all of them together. -->
## Working with git and GitHub here

These rules are the same in every Sequentia repository. They are repeated in each
one because this file is the only thing an agent is guaranteed to read, whatever
machine it is working from.

**Commits and pull requests name no tools; the author is the person responsible
for the change.** A commit message, a pull request body, a branch name, source,
comments, docs and issue text do not name the tool they were written with, and
carry no trailer, session link or session id from one. Tooling may add such
lines by default: compose the message without them rather than stripping them
afterwards.

**Author every commit as the person the session is working for.** Several people
commit in these repositories and an agent always runs on behalf of one of them,
so derive the author from the authenticated GitHub account rather than from a
list of names that goes stale the moment somebody new arrives:

    git -c user.name="$(gh api user --jq '.name // .login')" \
        -c user.email="$(gh api user --jq '"\(.id)+\(.login)@users.noreply.github.com"')" \
        commit ...

That address is the GitHub `noreply` form, which is what links a commit to its
account and keeps private addresses out of a public history. When `gh` is not
authenticated as the person the work belongs to, ask them instead of guessing.

**Never infer the author from `git log`.** The clones carry no `user.name` or
`user.email`, so `git commit` stops with "Author identity unknown" and the
nearest answer to hand is the author of the last commit — which is whoever
pushed last and says nothing about who is working now. Attributing a commit to
someone who did not write it puts their name on code they never reviewed, and
taking it back costs a history rewrite and a force-push over commits other
machines have already pulled.

**Every change lands through a pull request that you merge yourself, at once.**
There is no reviewer on this project; the pull request exists so the reasoning is
recorded beside the diff. Branch, push, open it, merge it, delete the branch, all
in one sitting. Pushing straight to the default branch is the rule most often
broken here, and it is the one that costs the record. A pull request stays open
only when the repository owner asks for that specific one, and that never carries
over to the next.

**Name branches `area/short-description`**: `fix/`, `doc/`, `feature/`, `test/`,
`build/`, or the component being changed. Never a tool name, a session id, or
`worktree-*`.

**Write the subject as `area: what changed`**, one line, 72 characters at the
outside and 50 where you can manage it. Put the reasoning in the body, and
explain why rather than what.

**These repositories are public and world-readable.** Never commit private keys,
seeds, `wallet.dat`, RPC credentials, `.env` files or API tokens. Read the diff
before every commit. Secrets belong on the server and in offline backups.

**A file belongs to the repository whose code it describes.** Decide which repo
owns it before writing it; if it landed in the wrong one, move it rather than
deleting it.

**Documentation is part of the change, not a follow-up.** A change that makes a
README, a doc page, a runbook or a code comment wrong is not finished until that
text is right again, in the same pull request as the code. Before you open the
pull request, search the repository for whatever you renamed, moved or removed —
the old binary name, the old path, the old flag, the old command — and fix every
hit. If the change falsifies another repository's documentation, that repository
gets its own pull request in the same sitting. A stale instruction costs a new
user more than a missing one: they trust it, run it, it fails, and the failure
reads as broken software rather than as an out-of-date sentence.

**Write documentation to be timeless.** Assume the reader is new, arrived today,
and wants to know what the software is and how to use it right now. They do not
care what changed, what it used to be called, or which version added what. So
write in the present tense about current behaviour, and leave the history out:
no changelogs, no "new in", no "recently", no "coming soon", no status or
progress sections, no roadmaps, no dated notes. Quote a version number only where
the reader cannot act without it, and prefer pointing at the file that carries it
over copying the digits. Timeless does not mean thin — what the product is, who
it is for, and how to install, configure and use it all still belong there, in
full. Documentation written this way survives a release without an edit, which is
what keeps it true; the history already has homes in the git log, the tags and
the release notes.

**Push the same day you commit.** The testnet server pulls only from GitHub, so a
branch left on one laptop is invisible to every other machine and to the box.
<!-- END SHARED AGENT CONVENTIONS -->
