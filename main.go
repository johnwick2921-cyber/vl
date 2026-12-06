package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	vliagent "vl/agent"
	"vl/api"
	"vl/auth"
	"vl/branding"
	"vl/config"
	"vl/crypto"
	"vl/expectancy"
	"vl/internal/nt8watchlog"
	"vl/internal/ownerpush"
	"vl/internal/retention"
	"vl/internal/tradealert"
	"vl/kernel"
	"vl/logger"
	"vl/manager"
	"vl/mcp"
	_ "vl/mcp/provider"
	"vl/researchsnapshot"
	"vl/security"
	"vl/store"
	"vl/telegram"
	"vl/telemetry"
	"vl/trader"

	"github.com/google/uuid"
	ntwire "vl/provider/ninjatrader"
	"vl/safe"
	ntTrader "vl/trader/ninjatrader"
)

func main() {
	// Initialize logger first so the .env outcome has somewhere to land
	// (logger.Init reads no environment variable, so config sees the same order)
	logger.Init(nil)

	// Load .env environment variables — fails open: on any error nothing is
	// set and every variable falls back to the process environment; the
	// outcome is logged once (WARN malformed / INFO absent / silent on success)
	loadDotEnv(".env")

	logger.Info("╔════════════════════════════════════════════════════════════╗")
	logger.Info("║           🚀 " + branding.ProductName() + " - AI-Powered Trading System              ║")
	logger.Info("╚════════════════════════════════════════════════════════════╝")

	// Initialize global configuration (loaded from .env)
	config.Init()
	cfg := config.Get()
	logger.Info("✅ Configuration loaded")

	// R2: security cannot import config (config → mcp → security cycle), so the
	// friend-mode redirect guard is wired here from the ONE parser.
	security.FriendModeEnabled = config.FriendInstanceEnabled

	// W-FRIEND-HOSTED Segment 2: a friend instance boots with the owner-only
	// surfaces off. Refuse an unsafe bind BEFORE anything listens — a friend
	// copy must never sit on 0.0.0.0 / :: / an empty address.
	if cfg.IsFriendInstance() {
		if err := validateFriendBind(cfg.APIServerHost, os.Getenv("NT_TCP_LISTEN_ADDR")); err != nil {
			logger.Fatalf("❌ friend instance refused: %v", err)
		}
		if !config.ValidFriendName(cfg.FriendName) {
			logger.Fatalf("❌ friend instance refused: VL_FRIEND_NAME=%q is not a valid friend name (lowercase a-z0-9, 2-20 chars)", cfg.FriendName)
		}
		// U7: a friend bot is Fatal unless its own secret material is present —
		// never the owner's, never the insecure default, never a keyless bot.
		if why := friendHardGuarantees(cfg, os.Getenv("NT_CONNECT_KEY")); why != "" {
			logger.Fatalf("❌ friend instance refused: %s", why)
		}
		logger.Info(friendBootLine(cfg.FriendName, cfg.APIServerHost, cfg.APIServerPort, ntwire.ListenAddr()))
	}

	// R6: the Friends page drives `systemctl --user`, which needs the user-bus
	// env a SYSTEM unit lacks. Report reachability once at boot (never fatal).
	logger.Info("friends control: systemctl --user reachable " + api.FriendControlSelfCheck())

	// m386: the Friends page is OFF unless VL_FRIENDS_PAGE=1. The boot line reads
	// the live flag so a box can be told at a glance whether the surface exists.
	logger.Infof("👥 friends page: %s (VL_FRIENDS_PAGE)", friendsPageWord(cfg.FriendsPage))

	// Initialize encryption service BEFORE database (so EncryptedString can decrypt on read)
	logger.Info("🔐 Initializing encryption service...")
	cryptoService, err := crypto.NewCryptoService()
	if err != nil {
		logger.Fatalf("❌ Failed to initialize encryption service: %v", err)
	}
	crypto.SetGlobalCryptoService(cryptoService)
	logger.Info("✅ Encryption service initialized successfully")

	// Initialize database from configuration
	// For backward compatibility: command line arg overrides config (SQLite only)
	if len(os.Args) > 1 {
		cfg.DBPath = os.Args[1]
	}
	// W-ONE-BUTTON M2 (MUST-2): resolve the installation data dir ONCE, with
	// the resolver the maintenance-hold CLI uses, BEFORE traders load (they
	// auto-start inside LoadTradersFromStore) so every entry gate reads the
	// hold file the CLI and the updater write.
	trader.SetMaintenanceDataDir(resolveMaintenanceDataDir(cfg.DBPath))
	// m451: the fill_price strikes (and the owner's acknowledgement) are kept in a
	// small atomic file beside the DB so a kill -9 deploy does not lift a standing
	// pause. Read at the data-truth boot wiring (trader.RegisterFillPrice).
	trader.SetFillPriceStatePath(cfg.DBPath + ".fillprice.json")
	// Ensure data directory exists (for SQLite)
	if cfg.DBType == "sqlite" {
		if dir := filepath.Dir(cfg.DBPath); dir != "." {
			if err := os.MkdirAll(dir, 0755); err != nil {
				logger.Errorf("Failed to create data directory: %v", err)
			}
		}
	}

	closeResearch := researchsnapshot.Start(cfg.DBPath+".research.db", func(line string) { logger.Infof("%s", line) }, func(line string) { logger.Warnf("%s", line) })
	defer closeResearch()
	logger.Infof("📋 Initializing database (%s)...", cfg.DBType)
	dbType := store.DBTypeSQLite
	if cfg.DBType == "postgres" {
		dbType = store.DBTypePostgres
	}
	st, err := store.NewWithConfig(store.DBConfig{
		Type:     dbType,
		Path:     cfg.DBPath,
		Host:     cfg.DBHost,
		Port:     cfg.DBPort,
		User:     cfg.DBUser,
		Password: cfg.DBPassword,
		DBName:   cfg.DBName,
		SSLMode:  cfg.DBSSLMode,
	})
	if err != nil {
		logger.Fatalf("❌ Failed to initialize database: %v", err)
	}
	defer st.Close()

	// P2-10 (audit 0926-system) — the logout blacklist persists across a
	// restart: revoked token fingerprints live in the DB, and expired rows
	// are pruned here at boot.
	auth.SetTokenBlacklistStore(st.RevokedTokens())
	if err := st.RevokedTokens().PruneExpired(time.Now()); err != nil {
		logger.Warnf("⚠️  prune expired token revocations failed: %v", err)
	}
	// P-E E3 — the worker_token_epoch the API compares cutover-worker tokens
	// against; a nil reader refuses every worker token (fail closed).
	auth.SetWorkerEpochReader(func() (int64, error) { return st.WorkerEpoch().Current() })
	// B6 — the boot line READS the live state: persistence is read from the
	// installed store (auth.BlacklistStoreEnabled), and the row count is what
	// the table holds right now (n/a when unreadable).
	persistState := "off"
	if auth.BlacklistStoreEnabled() {
		persistState = "on(db)"
	}
	if n, err := st.RevokedTokens().Count(); err == nil {
		logger.Infof("🛡 auth hardening (FIX-SEC): login-rate-limit=on(per-ip+per-account) · telegram-bind-code=owner-gated · logout-revocations=%s rows=%d", persistState, n)
	} else {
		logger.Warnf("🛡 auth hardening (FIX-SEC): login-rate-limit=on(per-ip+per-account) · telegram-bind-code=owner-gated · logout-revocations=%s rows=n/a (read failed: %v)", persistState, err)
	}

	// P6 (ledger-close 2026-08-19) — WARN+ERROR→DB log shipping. Attached
	// AFTER the store exists (the logger boots first); non-blocking by the
	// LogEventStore contract (select-default drop + single writer + daily
	// LOG_DB_RETENTION_DAYS prune).
	logger.AttachDBSink(func(tsMs int64, level, component, traderID, message, fieldsJSON string) {
		st.LogEvent().Enqueue(store.LogEventDB{
			TsUTC: tsMs, Level: level, Component: component,
			TraderID: traderID, Message: message, FieldsJSON: fieldsJSON,
		})
	})
	// Owner identity (2026-10-14): who the owner-only routes and the Telegram
	// bot trust, READ from the one resolver both use (store.ResolveOwner) —
	// never the first-created account by assumption. NONE is a WARN, printed
	// after the DB log sink is attached so it also lands in log_events.
	if owner := st.ResolveOwner(); owner.Resolved() {
		logger.Infof("%s", owner.BootLine())
	} else {
		logger.Warnf("%s", owner.BootLine())
	}
	// P2-1 — table retention: WIRED but DISABLED (owner ruling 2026-09-26:
	// "keep the database, we are testing"). Every RETENTION_*_DAYS knob defaults
	// to 0 = keep forever, so the boot run prunes nothing; the boot line READS
	// the resolved knobs and the live row counts. Trades/fills/receipts/plans
	// are never prunable.
	rc := retention.ResolveConfig()
	report := retention.RunDaily(st, time.Now(), rc)
	logger.Infof("%s", report.BootLine(rc))
	retention.StartDaily(context.Background(), st)

	logger.Infof("🧾 log-shipping active: WARN+ → log_events (retention %s days; async, drop-on-overload)",
		func() string {
			if v := os.Getenv("LOG_DB_RETENTION_DAYS"); v != "" {
				return v
			}
			return "30"
		}())

	// 6.7 (final-bundle) — one-time entry_confidence backfill from decision
	// records (flag-guarded, WHERE-scoped, additive; feeds the watcher scoring
	// table's history).
	st.BackfillEntryConfidence()

	// P0 pnl-record-integrity (2026-08-20) — one-time additive correction of
	// the 37 wrong recorded-PnL rows (originals preserved; readers COALESCE).
	st.CorrectHistoricalPnL()
	// ATTRIBUTION (2026-09-02) — one sentinel: day-plan-era CLOSED rows carrying
	// "" become UNRESOLVABLE. Idempotent, WHERE-scoped, pre-era history untouched.
	st.ConvergePlanLinkSentinel()
	// SEAM EXCLUSION (owner ruling 2026-09-03) — clears any grade a test-seam
	// row still carries and stamps the reason IN the row. This call was MISSING
	// from the 042ff360 boot: the boot line shipped and reported "excluded=3"
	// while nothing had been excluded — 573 and 574 still read D and F. The
	// pin below asserts the call exists, because a boot line without its
	// migration is a claim without a mechanism.
	st.StampSeamRowsExcluded()

	// T7 (2026-08-27) — stamp pnl_corrected on EVERY reconstructable closed MNQ
	// row (the column must be complete, not just the disagreements).
	st.BackfillPnlCorrectedAll()

	// Initialize installation ID for experience improvement (anonymous statistics)
	initInstallationID(st)

	// Set JWT secret
	auth.SetJWTSecret(cfg.JWTSecret)
	// P2-13 (audit 0926-system): print the READ state, never an unconditional
	// "configured" — the boot line must distinguish a custom secret from the
	// insecure default (class 45/49 shape).
	if cfg.JWTSecretIsDefault() {
		logger.Warnf("🔑 JWT secret: INSECURE DEFAULT (JWT_SECRET not set) — acceptable only for localhost; set JWT_SECRET before any network-exposed deploy")
	} else {
		logger.Info("🔑 JWT secret: configured (custom)")
	}

	// P0 timezone — CT is canonical for EVERY rendered time (owner rule
	// 2026-08-19). The host's local zone is ignored by every renderer.
	logger.Infof("🕐 Timezone pinned: %s (CT) — all prompts, cards, digests and logs render CT, host TZ ignored", kernel.CanonicalZone)

	// P0 2026-08-19 — print every effective AI parameter at startup so a silent
	// default can never hide again (the max_tokens=2000 disease). Any knob the
	// operator did NOT set explicitly is called out as a WARNING.
	ai := mcp.EffectiveAIParamsSnapshot(mcp.DefaultDeepSeekModel)
	logger.Infof("🧠 AI params in force: model=%s client_max_tokens=%d planner_max_tokens=%d temperature=%.2f top_p=%s timeout=%ds (HTTP ceiling; non-stream paths) planner_stream_idle=%ds planner_stream_total=%ds retries=%d backoff=%ds · truncated-responses=%d",
		ai.Model, ai.MaxTokens, trader.PlannerMaxTokens(), ai.Temperature, formatTopP(ai.TopP), ai.TimeoutSeconds, kernel.PlannerStreamIdleSeconds(), kernel.PlannerStreamTotalSeconds(), ai.MaxRetries, ai.RetryBackoffSeconds, mcp.TruncatedResponses.Load())
	unset := []string{}
	if !ai.MaxTokensSet {
		unset = append(unset, "AI_MAX_TOKENS")
	}
	if !ai.TemperatureSet {
		unset = append(unset, "AI_TEMPERATURE")
	}
	if !ai.TopPSet {
		unset = append(unset, "AI_TOP_P")
	}
	if !ai.TimeoutSet {
		unset = append(unset, "AI_TIMEOUT_SECONDS")
	}
	if !ai.MaxRetriesSet {
		unset = append(unset, "AI_MAX_RETRIES")
	}
	if !ai.RetryBackoffSet {
		unset = append(unset, "AI_RETRY_BACKOFF_SECONDS")
	}
	// P0 2026-08-19 — agent sub-call token caps are AI parameters too; audit
	// them the same way.
	ac := vliagent.AITokenCapsSnapshot()
	logger.Infof("🤖 agent sub-call caps: taskstate_summary=%d taskstate_incremental=%d replanner=%d",
		ac.TaskStateSummary, ac.TaskStateIncremental, ac.Replanner)
	if !ac.SummarySet {
		unset = append(unset, "AI_TASKSTATE_SUMMARY_MAX_TOKENS")
	}
	if !ac.IncrementalSet {
		unset = append(unset, "AI_TASKSTATE_INCREMENTAL_MAX_TOKENS")
	}
	if !ac.ReplannerSet {
		unset = append(unset, "AI_REPLANNER_MAX_TOKENS")
	}
	if len(unset) > 0 {
		logger.Warnf("⚠️ AI params at UNSET defaults (nobody chose these explicitly): %v — set them in .env if the defaults are not what you intend", unset)
	}

	// WebSocket market monitor is NO LONGER USED
	// The CME futures path reads the NT8 BarCache only (see the 📊 market
	// data boot line after trader load).
	// Commented out to reduce unnecessary connections:
	// go market.NewWSMonitor(150).Start(nil)
	// logger.Info("📊 WebSocket market monitor started")
	// time.Sleep(500 * time.Millisecond)
	// W-NO-BINANCE A: the old market-data-source literal that stood here was
	// false on the futures path (audit H20). The READ line
	// (trader.MarketDataBootLine) prints after the traders load, below.

	// Create TraderManager
	traderManager := manager.NewTraderManager()

	// ENTRY-MECHANICS ADDENDUM (2026-08-30) — align stored acceptance rules
	// with the new per-condition entry law BEFORE traders load their config
	// (the old "2x5m" string would contradict the validator → reject loops).
	if n1, n2, merr := st.Strategy().RepairAcceptanceRuleMigration(); merr != nil {
		logger.Warnf("⚠️ acceptance-rule migration FAILED: %v (resolver self-heals at read; fix the DB row)", merr)
	} else if n1+n2 > 0 {
		logger.Infof("🩹 acceptance-rule migration: strategy-level=%d session=%d (2x5m → 5m_close)", n1, n2)
	}
	// W1 SETTINGS TRUTH (2026-09-23) — consecutive_loss_halt and
	// day_plan.replan_cap are presence-aware now (absent inherits, an explicit
	// 0 is 0). One line per stored strategy: what is stored, what the previous
	// binary enforced, what this one enforces. READ-ONLY — nothing is
	// rewritten; a row whose effective value changes without a Studio save
	// confirming it is REFUSED at trader load (the ⛔ line names it).
	if rep, rerr := st.Strategy().SettingsTruthBootReport(os.Getenv); rerr != nil {
		logger.Warnf("🩺 settings truth: report unavailable (%v) — the per-trader load check still applies", rerr)
	} else {
		for _, line := range rep.Lines() {
			if strings.Contains(line, "CHANGED") {
				logger.Warnf("%s", line)
			} else {
				logger.Infof("%s", line)
			}
		}
	}

	// R22 PNL-TRUTH — OWNER RULING R1 (2026-10-14): the four manual NT8
	// shorts (#608 #609 #637 #640) leave the BOT record by EXCLUSION —
	// origin=manual, nothing deleted. NOT flag-guarded: the owner ordered
	// it, and an env flag the owner cannot see would leave −4,226 on the
	// dashboard. Guarded instead by the backup (no backup, no write), by a
	// WHERE on id AND trader id AND the adoption fingerprint, and by
	// idempotence (a second boot finds nothing pending and takes no backup).
	//
	// RT-10 (release #24): it runs BEFORE LoadTradersFromStore. It used to run
	// after the traders loaded (live 10-14: traders 08:22:38-40, migration
	// 08:22:50), so the first cycle read the unmigrated rows — hoang's first
	// track-record line said -4226.18/168 instead of -1024.18/164. It needs
	// only the store and cfg.DBPath (no trader), and a backup taken before any
	// trader runs is a quieter copy. One-shot on this box (Pending is 0); it
	// matters for a fresh install and the partner repo.
	{
		ran, backup := store.ManualOriginCounts{}, ""
		pending, pErr := st.Position().PendingManualOriginWork()
		switch {
		case pErr != nil:
			logger.Errorf("🧾 manual-origin migration NOT run — pending read failed: %v", pErr)
		case pending.Pending == 0:
			ran = pending
		default:
			if b, bErr := store.BackupBeforeManualOrigin(cfg.DBPath, time.Now().Format("20060102-150405")); bErr != nil {
				logger.Errorf("🧾 manual-origin migration ABORTED — backup failed, no backup no write: %v", bErr)
			} else if c, mErr := st.Position().RunManualOriginMigration(); mErr != nil {
				backup = b
				logger.Errorf("🧾 manual-origin migration failed: %v (backup %s)", mErr, b)
			} else {
				backup, ran = b, c
				logger.Warnf("🧾 manual-origin migration: marked %d row(s) %v origin=manual (owner ruling R1; NOTHING deleted, P&L untouched) · already=%d skipped=%d · backup %s",
					c.Marked, c.MarkedIDs, c.Already, c.Skipped, b)
			}
		}
		logger.Infof("🧾 %s", st.Position().ManualOriginBootLine(ran, backup))
	}
	// Load all traders from database to memory (may auto-start traders with IsRunning=true)
	// F12 SINK — REGISTERED BEFORE THE TRADERS LOAD. LoadTradersFromStore builds
	// the first trader, which lazily starts the TCP server, which reads this
	// hook ONCE at start. Registered after that call (as it was on the first
	// boot) the server starts with a nil sink and every received frame is
	// cached but never persisted — the gate keeps working, so nothing looks
	// wrong, and the forensic table stays empty forever. A write on a branch
	// nothing takes.
	// F12 (2026-09-03) — the NT8 AddOn's build id and the broker's order book.
	//
	// The build id is READ from the last frame that carried one, never from our
	// own source: VL_BUILD_ID has been bumped in the repo repeatedly while NT8
	// kept running an older compile, so a line sourced from the constant would
	// report success for a change that never landed (class 6 — proof is a
	// RECEIVED frame). It says match=NO, loudly, until the owner reloads.
	//
	// The snapshot line says which source cutover leg 4 will use. Before the
	// AddOn is reloaded that is the LEDGER, and the line says so — the wave's
	// own transition state, printed rather than assumed.
	ntTrader.SetOrderSnapshotSink(func(p ntwire.OrderSnapshotPayload) {
		b, merr := json.Marshal(p.Orders)
		if merr != nil {
			logger.Warnf("📸 order_snapshot: cannot marshal orders for storage: %v", merr)
			return
		}
		if err := st.NT8OrderSnapshots().Insert(&store.NT8OrderSnapshot{
			Account: p.Account, BuildID: p.BuildID, Reason: p.Reason,
			OrdersJSON: string(b), OrderCount: len(p.Orders),
			WorkingCount: len(p.WorkingOrders()),
			EmittedMs:    p.EmittedMs, ReceivedMs: time.Now().UnixMilli(),
		}); err != nil {
			// Forensics are worth having and never worth a frame. The cache
			// already holds the book the gate reads.
			logger.Warnf("📸 order_snapshot: store insert failed (frame still cached): %v", err)
		}
	})

	// F35 — persist the AddOn's last accounts_list frame so the installation
	// gate's sim_accounts leg can vouch for the bound accounts after a restart
	// with NT8 closed. Losing a write must never cost the wire its account list.
	ntTrader.SetAccountsListSink(func(accts []ntwire.AccountInfo) {
		now := time.Now().UnixMilli()
		rows := make([]store.NTAccountLast, 0, len(accts))
		for _, a := range accts {
			rows = append(rows, store.NTAccountLast{
				Name:         a.Name,
				IsSim:        a.IsSim,
				Connection:   a.Connection,
				ReceivedAtMs: now,
			})
		}
		if err := st.NTAccountsLast().Upsert(rows); err != nil {
			logger.Warnf("📇 accounts_list: persist failed (live list still served): %v", err)
		}
	})

	// m433 (release #52) — persist the AddOn's last positions frame per account
	// so the installation gate can quote "the last broker answer before the link
	// went quiet" after a restart with the broker connection down. Evidence for
	// one gate rule only; a failed write never costs the wire its cache.
	ntTrader.SetPositionsSink(func(account string, openCount int) {
		if err := st.NTPositionsLast().Upsert(account, openCount, time.Now().UnixMilli()); err != nil {
			logger.Warnf("📇 positions: persist failed (live cache still served): %v", err)
		}
	})

	// m471 L3-4: the owner-push channel starts BEFORE the traders load. A P0
	// raised while they load - a trader refused at boot because another one
	// already owns its account (boot_duplicate_symbol_account), a panic at
	// start - was pushed into a channel that did not exist yet and was lost.
	// The boot message itself is still sent below, once the rev is read.
	// A friend instance never starts it (and ownerpush refuses it independently).
	var ownerPushBootInfo ownerpush.BootInfo
	if !cfg.IsFriendInstance() {
		ownerPushBootInfo = ownerpush.Start(func(text string) error { return telegram.NotifyOwner(st, text) }, cfg.DBPath+".ownerpush.json")
		logger.Infof("📣 owner push: ops alerts (feed down/back, trader down, protection, unfillable bar hole, refused exits/stops, a trader refused at boot, boot) -> the owner's bound Telegram chat · outbound only · %s · deduped per episode · failed sends retried with backoff · %s · no-op when no chat is bound", ownerpush.Limits(), ownerpush.OutagePolicy())
		// Trade alerts (owner order 2026-11-28): one message per committed fill
		// change of a trader_positions row (opened / added / partly closed /
		// closed). A SEPARATE channel - own queue, worker and budget - so it never
		// takes an ops slot or delays an ops P0. Wired before the traders load so
		// a fill applied during load is announced. TRADE_ALERTS=off and the
		// per-trader switch are read per event; the line below is READ state.
		tradealert.Wire(st, func(text string) error { return telegram.NotifyOwnerTrade(st, text) })
		logger.Infof("📨 trade alerts: %s", tradealert.BootLine(st))
		// fix/nt8-autostart-1205: the updater worker starts NinjaTrader when it is
		// closed (and says when it cannot, or when NT8 runs unconnected); it has no
		// Telegram, so it appends its events to a ledger this pump pushes from.
		nt8Ledger := nt8watchlog.Path(filepath.Dir(cfg.DBPath))
		// round 2 (P3-4): an "AddOn link down" event for a spell the bot's own
		// nt8-link-down P0 already reported is not pushed again (one P0 per outage).
		nt8watchlog.Pump(context.Background(), nt8Ledger, nt8watchlog.SuppressSuperseded(ownerpush.Push, ownerpush.Spoken, logger.Infof), time.Now, 30*time.Second, logger.Infof)
		logger.Infof("🔁 nt8 watchdog pushes: %s -> owner push (kinds %s, %s, %s, %s) · every 30s · events older than %s are not pushed", nt8Ledger,
			nt8watchlog.KindStarted, nt8watchlog.KindStartFailed, nt8watchlog.KindNotConnected, nt8watchlog.KindRecovered, nt8watchlog.MaxAge)
	} else {
		logger.Infof("📨 trade alerts: trade_alerts=off (friend instance - no Telegram)")
	}
	if err := traderManager.LoadTradersFromStore(st); err != nil {
		logger.Fatalf("❌ Failed to load traders: %v", err)
	}
	// REAL ACCOUNT (2026-11-29): READ state — the kill switch (ships OFF; real
	// entries need VL_REAL_ACCOUNTS=on) and the owner's stored confirmations.
	logger.Infof("💵 real accounts: %s", trader.RealAccountsBootLine(st))

	// Display loaded trader information
	traders, err := st.Trader().List("default")
	if err != nil {
		logger.Fatalf("❌ Failed to get trader list: %v", err)
	}

	logger.Info("🤖 AI Trader Configurations in Database:")
	if len(traders) == 0 {
		logger.Info("  (No trader configurations, please create via Web interface)")
	} else {
		for _, t := range traders {
			status := "❌ Stopped"
			if t.IsRunning {
				status = "✅ Running"
			}
			idShort := t.ID
			if len(idShort) > 8 {
				idShort = idShort[:8]
			}
			logger.Infof("  • %s [%s] %s - AI Model: %s, Exchange: %s",
				t.Name, idShort, status, t.AIModelID, t.ExchangeID)
		}

		// FIX-RUNNING-FLAG — boot mismatch WARN: a trader the DB says is STOPPED
		// but that still has an open position or working (non-terminal) armed
		// order was almost certainly stopped by the double-start rollback, not by
		// the owner. READ-only: log a WARN naming the trader; no auto-start change.
		for _, t := range traders {
			if t.IsRunning {
				continue
			}
			var openPos, working int
			if ps, err := st.Position().GetOpenPositions(t.ID); err == nil {
				openPos = len(ps)
			}
			if as, err := st.ArmedOrders().ListNonTerminal(t.ID); err == nil {
				working = len(as)
			}
			if openPos > 0 || working > 0 {
				logger.Warnf("⚠️  boot mismatch: trader %q (%s) is marked STOPPED (is_running=0) but has %d open position(s) and %d working order(s) — it may have been stopped by a duplicate-start rollback while actually running", t.Name, t.ID, openPos, working)
			}
		}
	}

	// Plan 4 Task 23 — risk + audit endpoints are registered inside
	// api.NewServer / setupRoutes (gin router); see api/server.go for
	// POST /api/risk/force-flat, GET /api/risk/status, GET /api/audit/decisions.

	// Plan 4 Task 25 — Prometheus metrics endpoint (T25 owns this marker; T23 leaves space below).

	// Start API server
	// P1 — BOOT INTEGRITY ASSERTION. Runs before any trader cycles. A mismatch
	// with the intended release, or a drifted prompt golden, REFUSES TRADING for
	// this process (entries blocked; everything else stays read-only usable).
	integrity := kernel.AssertBootIntegrity()
	if integrity.Refused {
		logger.Errorf("%s", integrity.Line())
		logger.Errorf("🔐 TRADING REFUSED — %s", integrity.Reason)
		logger.Errorf("🔐 No new positions will be opened until this is fixed and the bot is restarted.")
	} else {
		logger.Infof("%s", integrity.Line())
	}
	// W-ONE-BUTTON M2 — the installation maintenance hold, every field READ.
	// The AddOn has usually not connected yet, so addon_ack prints n/a here.
	logger.Infof("%s", trader.MaintenanceBootLine(traderManager.GetAllTraders()))
	// W-NO-BINANCE A — the market-data sources, READ (replaces the old literal).
	logger.Infof("%s", trader.MarketDataBootLine(traderManager.GetAllTraders()))
	logger.Infof("%s", trader.MentorLatencyBootLine())
	logger.Infof("%s", trader.MentorSourcesBootLine(traderManager.GetAllTraders()))
	logger.Infof("%s", researchsnapshot.CurrentBootLine())
	// UI SERVING PATH (owner ruling 2026-09-03). Printed right after the boot
	// integrity line because it answers the same question about a different
	// artifact: is what is being SERVED the thing that was just BUILT. The
	// binary's build time comes from the integrity result above — one reader of
	// debug.ReadBuildInfo in the process, not two that can disagree.
	{
		binAt, perr := time.Parse(time.RFC3339, integrity.BuildTime)
		if perr != nil {
			binAt = time.Time{} // unknown → the staleness comparison is skipped, not guessed
		}
		// Judged by REV since 2026-09-16 (the served bundle's GUIDE_BUILT_REV vs
		// integrity.Revision); the build time rides along as a secondary field.
		// 🗂 is its OWN line: appending the resolved dir to 🖥 would change that
		// line's bytes and break every golden reading it, while an absent knob
		// is still a fact worth stating (n/a, never an empty gap).
		logger.Infof("🗂 %s", api.ReleaseDirBootLine())
		uiLine := api.UIServingBootLine(api.ResolvedDistDir(), binAt, integrity.Revision)
		if strings.Contains(uiLine, "STALE") || strings.Contains(uiLine, "served-by=none") {
			logger.Warnf("🖥 %s", uiLine)
		} else {
			logger.Infof("🖥 %s", uiLine)
		}
	}
	// PHASE 3.5 — clock health at boot (log-only; repeated at each session roll
	// by the trader loop). At boot the NT8 wire may not be up yet — the line
	// says "none" honestly rather than waiting.
	kernel.LogClockHealth("boot", "MNQ")
	// REGIME WAVE (Cutover 2, 2026-08-21) — one boot line per regime knob:
	// value + source, so the boot block self-documents the wave's enforcement.
	kernel.LogRegimeBootLedger()
	// PACK B (2026-08-26) — volume wave boot line: one line per shipped knob so
	// the boot block self-documents the wave (dispatch: boot adds the knobs).
	kernel.ApplyRoleMapOverrides(os.Getenv("LEVEL_ROLE_MAP"))
	kernel.LogVolumeWaveBoot() // PRE-SUNDAY F5 (2026-08-28) — scenario schema ledger: the full
	// condition vocabulary in the boot block, so a schema change can never
	// ship silently again (the 8th-condition parse-reject class).
	logger.Infof("📜 %s", kernel.ScenarioSchemaLedger())
	// ENTRY-MECHANICS (E1-E9, 2026-08-30) — the confirm-rule enum + the entry
	// knobs in the boot block: the 5-rule vocabulary and the seam state must be
	// verifiable from the boot line alone (the owner's cutover checklist).
	logger.Infof("🔐 %s", kernel.ConfirmRuleLedger())
	logger.Info(kernel.ConfirmationBootLine())
	// CLASS 35 (2026-09-01) — the re-plan budget accounting mode in the boot
	// block: which trigger classes spend, which are free, and the counter key.
	logger.Infof("🧮 %s", store.ReplanBudgetBootLine())
	// CLASS 36 (2026-09-01) — planner preflight scope in the boot block.
	logger.Infof("🗓 %s", trader.PreflightBootLine())
	// 0B (2026-09-02) — the exit posture in one line: the stop composition, the
	// suspended mechanisms, the Stage-A size and the boot-sweep re-arm.
	logger.Infof("🛑 %s", trader.ExitPolicyBootLineLive(kernel.MinSLATRMult()))
	// CLASS 45 (2026-09-02) — what the prompt now feeds forward. Boot ORDER by
	// name (owner ruling): 📜 prompt feeds forward → ⏱ wakes → 🚫 no-chase.
	logger.Infof("📜 %s", kernel.PromptFeedsForwardBootLine(-1, 0, kernel.MinSLATRMult()))
	// CLASS 47 (2026-09-02) — wake cadence: every field READ from its resolver.
	logger.Infof("⏱ %s", trader.WakeCadenceBootLine())
	logger.Infof("🧭 %s", trader.PlanLivenessBootLine(st))
	// INVALIDATION-WIRED (2026-09-03) — the arm gate's new leg and the
	// armed-under surfaces, both READ from the code that implements them.
	logger.Infof("🛡 %s", trader.ArmGateBootLine())
	// DATA-INTEGRITY (2026-09-03) — D7. Both lines READ.
	logger.Infof("🧮 %s", store.DataIntegrityBootLine(kernel.TouchOrdinalSeed != nil))
	logger.Infof("🧮 %s", st.AbConfirm().E8BootLine())
	{
		// D6 — flag-guarded recompute of the short counterfactuals. Default OFF
		// and the line above reports the state either way. Backup first: no
		// backup, no write.
		if store.E8BackfillEnabled() {
			if b, bErr := store.BackupBeforeE8Backfill(cfg.DBPath, time.Now().Format("20060102-150405")); bErr != nil {
				logger.Errorf("🧮 e8 backfill ABORTED — backup failed: %v", bErr)
			} else {
				res, rErr := st.AbConfirm().BackfillShortRows(func(planID string, version int, scenario string) (string, bool) {
					return e8ScenarioDirection(st, planID, version, scenario)
				})
				if rErr != nil {
					logger.Errorf("🧮 e8 backfill failed: %v", rErr)
				} else {
					logger.Infof("🧮 e8 short rows recomputed=%d · unrecomputable fill-bar=%d no-inputs=%d no-direction=%d · longs untouched=%d (backup %s)",
						res.Recomputed, res.BadFillBar, res.NoInputs, res.NoDirection, res.LongsUntouched, b)
				}
			}
		}
	}
	// ADHERENCE REGRADE (owner ruling 2026-09-03) — flag-guarded. Default OFF,
	// and the line reports what is PENDING either way, so the count is visible
	// without arming anything. Backup first: no backup, no write.
	{
		pending, _ := st.Position().StuckAdherenceRows()
		regraded, backup := 0, ""
		if store.AdherenceRegradeEnabled() && len(pending) > 0 {
			before, _ := st.Position().AdherenceDistribution()
			if b, bErr := store.BackupBeforeRegrade(cfg.DBPath, time.Now().Format("20060102-150405")); bErr != nil {
				logger.Errorf("🩹 adherence regrade ABORTED — backup failed: %v", bErr)
			} else {
				backup = b
				if n, rErr := st.Position().RegradeStuckAdherence(); rErr != nil {
					logger.Errorf("🩹 adherence regrade failed: %v", rErr)
				} else {
					regraded = n
					after, _ := st.Position().AdherenceDistribution()
					logger.Infof("🩹 adherence distribution before %v → after %v (cleared rows are ungraded until W5 recomputes them)", before, after)
				}
			}
		}
		logger.Infof("🩹 %s", store.AdherenceRegradeBootLine(len(pending), regraded, store.AdherenceRegradeEnabled(), backup))
		logger.Infof("🧪 %s", st.SeamExclusionBootLine())
		// WAVE A / D1e + D2c — THE RECORD. Flag-guarded, backup first, counted.
		// The line reports what is PENDING when the flag is off, so the counts
		// are visible without arming anything (the adherence-regrade idiom).
		{
			armed := store.WaveARecordMigrateEnabled()
			ran, backup := store.WaveACounts{}, ""
			if armed {
				pending := st.PendingWaveAWork()
				if pending.TouchRows == 0 && pending.MAEZeroed == 0 && pending.MFEZeroed == 0 {
					logger.Infof("📐 wave-A record migration armed but there is nothing to do — every row is already classified")
				} else if b, bErr := store.BackupBeforeWaveA(cfg.DBPath, time.Now().Format("20060102-150405")); bErr != nil {
					logger.Errorf("📐 wave-A record migration ABORTED — backup failed, no backup no write: %v", bErr)
				} else {
					backup = b
					if c, mErr := st.RunWaveARecordMigration(); mErr != nil {
						logger.Errorf("📐 wave-A record migration failed: %v", mErr)
					} else {
						ran = c
						logger.Warnf("📐 wave-A record migration: %d duplicate + %d legacy touch rows marked (NEVER deleted, never blessed) · mae 0→NULL on %d row(s) %v · mfe 0→NULL on %d row(s) · backup %s",
							c.TouchDuplicate, c.TouchLegacy, c.MAEZeroed, c.MAEZeroIDs, c.MFEZeroed, b)
					}
					// D2d — THE BACKFILL, three-state. It was built in wave 1A
					// and never run, which is the whole reason trade_excursions
					// reads 0: not a broken writer, an unpopulated corpus. From
					// epoch so the WHOLE history is in scope — the CLI's
					// documented `-backfill 2026-08-15` covers only rows entered
					// on or after that date and silently leaves the rest out.
					// Empty symbol and trader mean ALL — no literal to drift.
					if res, bfErr := trader.BackfillExcursions(st, "", "", time.Unix(0, 0), time.Now()); bfErr != nil {
						logger.Errorf("📐 excursion backfill failed: %v", bfErr)
					} else {
						logger.Warnf("📐 excursion backfill: scanned=%d computed=%d unrecomputable=%d (no 1m coverage — those rows keep NULLs, never zeros) levels_resolved=%d",
							res.Scanned, res.Computed, res.NoCoverage, res.LevelsFound)
					}
				}
			}
			logger.Infof("📐 %s", st.WaveARecordBootLine(armed, ran, backup))
		}
		// R22 PNL-TRUTH manual-origin migration: MOVED before the traders load
		// (RT-10, release #24) — see "R22 PNL-TRUTH — OWNER RULING R1" above
		// LoadTradersFromStore.
		// 1B D7 — the calibrated detector and the two tables that record it.
		logger.Infof("🔬 %s", kernel.DetectorBootLine(st.TouchOutcomes().CountOutcomes(), st.CandidatePool().CountPool()))

		// W1 EPISODE CONTRACT (2026-09-10) — the unit of opportunity, RECORDED.
		//
		// The 95f387ae boot shipped this wave with ONE of four items wired;
		// these are the other three call sites, and the A29 gate now holds all
		// of them (trader/wiring_gate_test.go). A29 in one line: built is not
		// wired, and a passing unit test cannot tell the difference.
		//
		// Empty trader means ALL, the same convention BackfillExcursions uses
		// above — a boot-time caller has no single trader in hand and must not
		// invent one.
		if to := st.TouchOutcomes(); to != nil {
			// D4 — the three-state backfill, ONE SHOT at boot. It marks what it
			// cannot recompute rather than reconstructing it; on the live
			// archive it recomputes zero, which is the research's claim
			// MEASURED and is the finding, not a failure.
			bf, bfErr := to.BackfillOpportunities("")
			if bfErr != nil {
				logger.Errorf("🎫 episode backfill failed: %v", bfErr)
			}
			// The counts the boot line prints are READ from the table just
			// touched, so the line cannot claim a number the process did not
			// compute (A: boot lines are READ, never literal).
			// The counts the boot line prints are READ from the table just
			// touched, so the line cannot claim a number the process did not
			// compute (boot lines are READ, never literal). The session-day
			// boundary is kernel.CMESessionDayStart — the SAME resolver the
			// rest of the system uses for "today", not a midnight of my own.
			sinceMs := kernel.CMESessionDayStart(time.Now()).UnixMilli()
			open, oErr := to.CountOpenOpportunities("")
			byOutcome, cErr := to.CountClosedByOutcome("", sinceMs)
			if oErr != nil || cErr != nil {
				logger.Warnf("🎫 episodes: counts unavailable at boot (open=%v closed=%v) — the line prints what it could read", oErr, cErr)
			}
			var closed int64
			for _, n := range byOutcome {
				closed += n
			}
			logger.Infof("%s", store.EpisodeBootLine(store.EpisodeBootCounts{
				Open:              open,
				ClosedToday:       closed,
				NeverReached:      byOutcome[store.OpportunityNeverReached],
				ReachedDeclined:   byOutcome[store.OpportunityReachedDeclined],
				ConfirmedNotArmed: byOutcome[store.OpportunityConfirmedNotArmed],
				ArmedNotFilled:    byOutcome[store.OpportunityArmedNotFilled],
				Filled:            byOutcome[store.OpportunityFilled],

				// BackfillRan distinguishes "ran and found nothing" from "has
				// not run" — the zero this wave expects is a MEASUREMENT, and
				// it must not render the same as an absence.
				BackfillRan:            bfErr == nil,
				BackfillRecomputed:     int64(bf.Recomputed),
				BackfillUnrecomputable: int64(totalUnrecomputable(bf)),
			}))

			// W2 FADE PERMISSION (2026-09-10) — a LABEL and a COUNTER, never a
			// gate. The backfill runs ONE SHOT here, per trader, with the clock
			// set to each episode's OPEN (never the completed session — round 11).
			// It is three-state (A30) and its counts are READ onto the boot line.
			// A fault in it must never stop the boot (A10): every branch WARNs.
			var fadeBF store.FadeBackfillResult
			for _, at := range traderManager.GetAllTraders() {
				if at == nil {
					continue
				}
				r := at.BackfillFadePermission(store.DayPlanEraStart.UnixMilli())
				fadeBF.Ran = fadeBF.Ran || r.Ran
				fadeBF.Recomputed += r.Recomputed
				fadeBF.Unrecomputable += r.Unrecomputable
				fadeBF.Untouched += r.Untouched
			}
			logger.Infof("%s", trader.FadePermissionBootLine(st, time.Now(), fadeBF))
			// 101 D2 (2026-09-16) — the chart across the roll. The flag is READ
			// (A11); the readers it gates live in api/ only and the decision
			// readers are contract-scoped and untouched (E4).
			logger.Infof("📈 chart: across-roll=%s · prior contracts fill strictly before the current contract's first live row · prior-segment stitch=%s · limit max=%d · decision readers=current-contract-only",
				api.ChartAcrossRollResolved(), api.ChartRollStitchResolved(), 20000)

			// ONE SETUP (dispatch 102, 2026-09-10) — D9's two backfills, three-state,
			// ONE SHOT per trader: verdicts at each episode's OPEN since W2's boot,
			// follow-plans since W1's boot through the roll wave's contract filter.
			// Then D8's boot line, every field READ. A fault never stops the boot.
			var osBF store.OneSetupBackfillResult
			var fpBF store.FollowBackfillResult
			var osIDs []string
			for _, at := range traderManager.GetAllTraders() {
				if at == nil {
					continue
				}
				osIDs = append(osIDs, at.GetID())
				v := at.BackfillOneSetupVerdicts(store.OneSetupVerdictEraStart.UnixMilli(), time.Now())
				osBF.Ran = osBF.Ran || v.Ran
				osBF.Recomputed += v.Recomputed
				osBF.Unrecomputable += v.Unrecomputable
				osBF.Untouched += v.Untouched
				f := at.BackfillFollowPlans(store.FollowPlanEraStart.UnixMilli(), time.Now())
				fpBF.Ran = fpBF.Ran || f.Ran
				fpBF.Recomputed += f.Recomputed
				fpBF.Unrecomputable += f.Unrecomputable
				fpBF.Untouched += f.Untouched
			}
			geometryBootNow := time.Now()
			logger.Infof("%s", trader.OneSetupBootLine(st, geometryBootNow, osIDs, osBF, fpBF))
			logger.Infof("%s", trader.StructuralGeometryBootLine(st, geometryBootNow, osIDs...))
		}
	}
	// W3 D7 (2026-09-09) — the map posture. Per-READ counts are n/a at boot (no
	// planner read has happened); `cap` is LABELLED per-trader because this
	// process serves several traders and none of their values is global.
	// pwh/pwl seatable reflects whether a DAILY bar source is actually installed
	// — the prior-week anchors come from daily bars, never from the 1m ring.
	logger.Infof("%s", kernel.MapBootLine(kernel.DefaultMaxLevels, kernel.PlanHardMaxLevels, kernel.DailySourceInstalled()))
	// W-TF D6 (2026-09-10) — which timeframes every detector runs on. The
	// detection set and the detector names are READ from their tables, so the
	// line cannot claim a pass the binary does not perform; per-tf counts are
	// n/a until a read happens and ride TFReadLine. The daily/weekly tier and
	// the htf weight are both marked [I]: round 12 establishes no timeframe
	// hierarchy and E4 measures both.
	logger.Infof("%s", kernel.TFBootLine(kernel.DefaultHTFDetectionTFs, kernel.HTFDetectorCount()))
	// VOID PARITY (2026-09-02) — the ONE scope the prompt's VOID list and the
	// write-site validator both read. Every field READ from its resolver.
	logger.Infof("📜 %s", kernel.VoidScopeBootLine())
	// NO-TRADE BAND (2026-09-02) — the windows the gate, the grader and the
	// card all read, and where each one comes from. Every field resolved.
	logger.Infof("🗓 %s", kernel.NoTradeBandBootLine())
	// TRADE EXCURSIONS (wave 1A, 2026-09-02) — how many positions have a path
	// recorded, how many were rebuilt from the tape, and how many the tape
	// does not reach. Every number READ from the table.
	logger.Infof("📐 %s", st.TradeExcursions().ExcursionBootLine())
	// EXPECTANCY (wave 1D, 2026-09-03) — the per-condition table, READ. Every
	// number comes from the table just built, so the line cannot claim a cell
	// count the process did not compute. A failure here WARNs and boots on:
	// this is a read model and it may never stop the loop (class 23 / A10).
	if xt, xerr := expectancy.LoadAndBuildAt(st.GormDB(), time.Now()); xerr != nil {
		logger.Warnf("📊 expectancy: table unavailable at boot: %v", xerr)
	} else {
		logger.Infof("%s", xt.BootLine())
	}
	// P&L-TRUTH WAVE (2026-09-01) — corrected-column guard in the boot block.
	logger.Infof("🧾 %s", store.PnLSurfacesBootLine())
	// CANCEL-CONFIRMATION (2026-09-06) — a send is not a settlement. Every
	// field READ; the reconciliation half prints n/a until a broker book exists,
	// because at process start there is none and a number here would be invented.
	// The far-side build id arrives on the first hello/heartbeat — at this
	// point there is none yet, and the line reads it as n/a (report regime).
	logger.Infof("🧾 %s", trader.CancelBootLine(st, trader.ReconcileCounts{}, time.Now().UnixMilli(), ""))
	// THE DESK STRIP (2026-09-06) — one read, one row per fact the owner needs.
	// The UNKNOWN count is per-request, so at boot the line says n/a instead of
	// printing a zero it has not measured.
	// 🔭 and not 🖥: the screen glyph already belongs to the UI-serving line at
	// :305 (dist staleness), and two lines under one glyph make any watcher
	// keyed on it ambiguous (A24).
	logger.Infof("🔭 %s", trader.DeskBootLine(nil))
	// ATTRIBUTION — counts READ from the table, never a literal.
	logger.Infof("🔗 %s", st.AttributionBootLine())
	logger.Infof("⚙ %s", store.KnobRegistryBootLine())
	logger.Infof("%s", trader.ArmsBootLine())
	// SESSION RISK (2026-09-09, dispatch 104 D5) — every field READ from the
	// code that enforces it, and every invented threshold carries its evidence
	// tier. The daily limit prints DECORATIVE when either toggle is off, in the
	// owner's own words, because a limit that is displayed but not enforced is
	// worse than no limit: it is a limit someone is relying on.
	logger.Infof("🛑 %s", trader.SessionRiskBootLineForBoot(st))
	// BRACKET-OCO SEPARATION (2026-09-07) — D7. Three of these fields describe
	// the C# AddOn, which this process cannot read from its own source, so they
	// are read from the broker's book and print n/a until one arrives. At boot
	// there is no book and no far-side build id, so this line is mostly n/a BY
	// DESIGN: a resolved "entry-oco=own" here would be a Go constant claiming
	// the AddOn's behaviour (A11/A24).
	logger.Infof("🧷 %s", trader.BracketsBootLine(nil, false, "", 0))
	// LOOK TWICE (2026-11-24) — READ from PROTECTION_CONFIRM_MS.
	logger.Infof("🧷 %s", trader.ProtectionConfirmBootLine())
	// OWN REVERSE (look twice C) — READ from OWN_REVERSE.
	logger.Infof("🔁 %s", trader.OwnReverseBootLine())
	logger.Infof("🎛 %s", kernel.EntryLawBootLedger(nil)) // P1.4 (ledger-close 2026-08-19) — clock-guard block: live host-RTC drift,
	// guard-timer freshness, last resync/check state. Log-only, best-effort.
	kernel.LogClockGuardBoot()
	// P4 (ledger-close 2026-08-19) — half-days boot line: loaded count + the
	// next upcoming early close. Fail-open on a bad file.
	trader.LogHalfDaysBoot(time.Now())

	// D6 (owner ruling 2026-09-07) — THE SESSION CALENDAR SAYS WHICH DAY IT IS,
	// once at boot. Every field is READ from the calendar the gate consults, and
	// an unsourced date is counted rather than hidden: a calendar nobody has
	// checked must not read like a checked one.
	logger.Infof("🗓 %s", kernel.SessionCalendarBootLine(time.Now()))

	// PLACE CONFIRMATION (2026-09-07) — the placement side of class 81. The
	// The reason producer is deferred to the next owner-run AddOn wave.
	// h1 omits the field; the line states that missing evidence explicitly.
	logger.Infof("📤 %s", trader.PlaceConfirmBootLine(false))

	// SANDBOX: a demo instance has no NT8 wire, so install a deterministic
	// synthetic bar feed — without it level_facts/price/chart/armor are all empty.
	if cfg.SandboxMode {
		api.InstallSandboxBars("MNQ", 30231.5)
		logger.Warnf("🧪 SANDBOX MODE — synthetic bars installed, canned planner replies, no live trading")
	}

	server := api.NewServer(traderManager, st, cryptoService, cfg.APIServerHost, cfg.APIServerPort)

	// R14: the friend alert monitor starts at BOOT (owner only), not on the
	// first Friends page read.
	server.StartFriendMonitor()

	// Create hot-reload channel for Telegram bot; wire it to the API server
	// so that POST /api/telegram can trigger a bot restart when the token changes.
	telegramReloadCh := make(chan struct{}, 1)
	server.SetTelegramReloadCh(telegramReloadCh)

	// Start the VLi web agent on top of the current dev branch services.
	vliAgent := vliagent.New(traderManager, st, nil, slog.Default())
	agentWeb := vliagent.NewWebHandler(vliAgent, slog.Default())
	server.RegisterAgentHandler(agentWeb)
	vliAgent.Start()
	defer vliAgent.Stop()

	safe.GoNet("api-server", "", func() {
		if err := server.Start(); err != nil {
			logger.Fatalf("❌ Failed to start API server: %v", err)
		}
	})

	// Start Telegram bot (if TELEGRAM_BOT_TOKEN is configured). A friend
	// instance has no Telegram (W-FRIEND-HOSTED Segment 2, S7): the agent is
	// never started, so a leaked owner token in a friend .env cannot post.
	if !cfg.IsFriendInstance() {
		safe.GoNet("telegram-bot", "", func() { telegram.Start(cfg, st, telegramReloadCh) })
		// m432 (release #52): ops P0 alerts that matter while the bot cannot
		// trade (feed down, trader down, unprotected position, an unfillable
		// bar hole) also reach the owner's bound chat — OUTBOUND text only,
		// deduped + rate-limited + async (internal/ownerpush). A friend
		// instance never gets here (and ownerpush refuses it independently).
		// m442: the sender RETURNS its outcome (a failed send is retried, not lost),
		// held + deduped state survives a restart (file beside the DB), and the
		// owner is told when the bot starts (rev + how the last process ended).
		// m471: the channel itself is started BEFORE the traders load (see
		// ownerPushBootInfo above); only the boot message waits for this point.
		bootKey, bootText := ownerpush.BootMessage(integrity.Revision, ownerPushBootInfo, integrity.Refused, time.Now())
		ownerpush.Push(bootKey, bootText)
		// m448 (release #54): the nightly data report rides the same owner-push
		// channel, once per CME session day after the 16:00 CT close.
		startNightlyDataReport(cfg.DBPath, st, traderManager)
		logger.Info("📊 nightly data report: once per CME session day at 16:10 CT -> the owner's bound Telegram chat · why no trade per trader (mentor funnel / AI cycle failures) first, then bars expected vs stored, holes, feed down, drops, trades+P&L, refusals, backup restore test · every figure read, n/a when unknown")
	}

	// Wait for interrupt signal
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	logger.Info("✅ System started successfully, waiting for trading commands...")
	logger.Info("📌 Tip: Use Ctrl+C to stop the system")

	<-quit
	ownerpush.MarkCleanShutdown() // m442: the next boot push says "stopped cleanly", not "died"
	logger.Info("📴 Shutdown signal received, closing system...")

	if err := server.Shutdown(); err != nil {
		logger.Warnf("⚠️ HTTP server shutdown error: %v", err)
	}
	logger.Info("✅ HTTP server stopped")

	// VLiAgent.Stop() is handled by defer above

	// Stop all traders
	traderManager.StopAll()
	logger.Info("✅ System shut down safely")
}

// initInstallationID initializes the anonymous installation ID for experience improvement
// This ID is persisted in database and used for anonymous usage statistics
func initInstallationID(st *store.Store) {
	const key = "installation_id"

	// Try to load from database
	installationID, err := st.GetSystemConfig(key)
	if err != nil {
		logger.Warnf("⚠️ Failed to load installation ID: %v", err)
	}

	// Generate new ID if not exists
	if installationID == "" {
		installationID = uuid.New().String()
		if err := st.SetSystemConfig(key, installationID); err != nil {
			logger.Warnf("⚠️ Failed to save installation ID: %v", err)
		}
		logger.Infof("📊 Generated new installation ID: %s", installationID[:8]+"...")
	}

	// Set installation ID in experience module
	telemetry.SetInstallationID(installationID)
}

// formatTopP renders the top_p value for the startup log (0 = omitted).
func formatTopP(v float64) string {
	if v <= 0 {
		return "omitted"
	}
	return fmt.Sprintf("%.2f", v)
}

// isAllInterfacesHost reports whether a bind host is a bind-everything address:
// empty, or a literal IP whose IsUnspecified() is true (0.0.0.0 / ::). U11: the
// check is net.ParseIP-based, not a string switch, so a hostname or a scoped
// address is never misread as "all interfaces".
func isAllInterfacesHost(h string) bool {
	s := strings.TrimSpace(h)
	if s == "" {
		return true
	}
	ip := net.ParseIP(s)
	return ip != nil && ip.IsUnspecified()
}

// validateFriendBind refuses a friend instance whose web or NinjaTrader bind
// would expose it on every interface. apiHost is cfg.APIServerHost; ntListen is
// the raw NT_TCP_LISTEN_ADDR env value (host:port, or a bare host). U11: the
// host must be a LITERAL IP (never a hostname), so the friend bot can only ever
// bind a concrete tunnel address. Values are READ, never fabricated.
func validateFriendBind(apiHost, ntListen string) error {
	if isAllInterfacesHost(apiHost) {
		return fmt.Errorf("API_SERVER_HOST must be a specific address, not %q", strings.TrimSpace(apiHost))
	}
	if net.ParseIP(strings.TrimSpace(apiHost)) == nil {
		return fmt.Errorf("API_SERVER_HOST must be a literal IP address, got %q", strings.TrimSpace(apiHost))
	}
	if ntListen == "" {
		return fmt.Errorf("NT_TCP_LISTEN_ADDR must be set to the friend's tunnel address, not empty")
	}
	host, _, err := net.SplitHostPort(ntListen)
	if err != nil {
		// A bare host (no port) is still a bind target; judge the whole string.
		host = ntListen
	}
	if isAllInterfacesHost(host) {
		return fmt.Errorf("NT_TCP_LISTEN_ADDR must not bind every interface, got host %q", strings.TrimSpace(host))
	}
	if net.ParseIP(strings.TrimSpace(host)) == nil {
		return fmt.Errorf("NT_TCP_LISTEN_ADDR must be a literal IP address, got host %q", strings.TrimSpace(host))
	}
	return nil
}

// friendHardGuarantees returns "" when the friend boot requirements (U7) are
// met, else the reason the boot must be refused: a friend bot needs its OWN
// non-empty connect key and a JWT secret that is not the insecure default.
func friendHardGuarantees(cfg *config.Config, ntConnectKey string) string {
	if strings.TrimSpace(ntConnectKey) == "" {
		return "NT_CONNECT_KEY is empty — a friend bot must have its own connect key"
	}
	if cfg.JWTSecretIsDefault() {
		return "JWT_SECRET is the insecure default — a friend bot must have its own secret"
	}
	return ""
}

// friendBootLine renders the friend startup line (W-FRIEND-HOSTED Segment 2).
// Every field is READ from the caller — the web and NT addresses come off the
// live config / env, never a literal (boot lines are READ, class 45).
func friendBootLine(name, webHost string, webPort int, ntAddr string) string {
	return fmt.Sprintf("👥 friend instance %s · web %s:%d · nt %s", name, webHost, webPort, ntAddr)
}

// friendsPageWord renders the m386 boot-line word ("on"/"off") for the
// VL_FRIENDS_PAGE flag — one place, so the boot line and any future reader
// agree on the wording.
func friendsPageWord(enabled bool) string {
	if enabled {
		return "on"
	}
	return "off"
}

// totalUnrecomputable sums the three-state backfill's reason buckets. It is a
// SUM OF WHAT WAS COUNTED, never a separate tally that could disagree with the
// map it summarises (class 97: one source, both readers).
func totalUnrecomputable(r store.BackfillResult) int {
	n := 0
	for _, v := range r.Unrecomputable {
		n += v
	}
	return n
}

// e8ScenarioDirection resolves the scenario's direction for the E8 short-row
// backfill. It reads the BASE doc's Direction directly — no fold, no overlay:
// the recompute sees the scenario as authored. That is exactly what makes it a
// HISTORICAL reader (CTO 03:31, 6th order): the E8 backfill re-scores PAST
// short rows, so an overlay applied after the trade closed must not change
// that trade's attribution — the BASE doc governs, and overlays are
// deliberately invisible (the same rule as trade_excursion_backfill.go:148 and
// expectancy/aggregate). (Extracted from the inline closure at main.go:402 so
// a main-package test can pin it at the production call site.)
func e8ScenarioDirection(st *store.Store, planID string, version int, scenario string) (string, bool) {
	row, e := st.Plan().GetPlan(planID, version)
	if e != nil || row == nil {
		return "", false
	}
	var doc kernel.PlanDoc
	if json.Unmarshal([]byte(row.Doc), &doc) != nil {
		return "", false
	}
	for _, sc := range doc.Scenarios {
		if sc.ID == scenario {
			return sc.Direction, sc.Direction != ""
		}
	}
	return "", false
}
