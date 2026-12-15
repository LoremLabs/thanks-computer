// Package app is the chassis entrypoint, factored out of cmd/txco so a
// downstream build (e.g. an overlay that blank-imports extra store
// backends) can reuse the exact boot orchestration instead of forking
// main. cmd/txco/main.go is now a thin shim that calls Run; behavior is
// byte-for-byte unchanged.
package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kvtools/valkeyrie"
	boltdb "github.com/loremlabs/thanks-computer/chassis/kv/boltstore"
	_ "github.com/mattn/go-sqlite3"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/admission"
	"github.com/loremlabs/thanks-computer/chassis/artifact"
	_ "github.com/loremlabs/thanks-computer/chassis/artifact/filestore" // registers the "file" backend
	"github.com/loremlabs/thanks-computer/chassis/attached"
	"github.com/loremlabs/thanks-computer/chassis/auth/registry"
	"github.com/loremlabs/thanks-computer/chassis/authn"
	chcal "github.com/loremlabs/thanks-computer/chassis/calendar"
	"github.com/loremlabs/thanks-computer/chassis/cli"
	"github.com/loremlabs/thanks-computer/chassis/config"
	chcon "github.com/loremlabs/thanks-computer/chassis/contacts"
	"github.com/loremlabs/thanks-computer/chassis/dbcache"
	chdrive "github.com/loremlabs/thanks-computer/chassis/drive"
	_ "github.com/loremlabs/thanks-computer/chassis/drive/filestore" // registers the "file" drive object backend
	"github.com/loremlabs/thanks-computer/chassis/drive/scheduledsink"
	"github.com/loremlabs/thanks-computer/chassis/gitstore"
	chimap "github.com/loremlabs/thanks-computer/chassis/imap"
	chipp "github.com/loremlabs/thanks-computer/chassis/ipp"
	"github.com/loremlabs/thanks-computer/chassis/kv/redisstore"
	"github.com/loremlabs/thanks-computer/chassis/logging"
	chnotebook "github.com/loremlabs/thanks-computer/chassis/notebook"
	"github.com/loremlabs/thanks-computer/chassis/ready"
	"github.com/loremlabs/thanks-computer/chassis/repl"
	"github.com/loremlabs/thanks-computer/chassis/scheduled"
	"github.com/loremlabs/thanks-computer/chassis/secrets"
	"github.com/loremlabs/thanks-computer/chassis/server"
	"github.com/loremlabs/thanks-computer/chassis/snapshot"
	chsource "github.com/loremlabs/thanks-computer/chassis/source"
	chstate "github.com/loremlabs/thanks-computer/chassis/state"
	"github.com/loremlabs/thanks-computer/chassis/sysops"
	"github.com/loremlabs/thanks-computer/chassis/workspace"
	"github.com/loremlabs/thanks-computer/chassis/workspace/detach"
	dbschemas "github.com/loremlabs/thanks-computer/db"
)

// BuildInfo carries the ldflag-injected build identity. The values live
// in the `main` package of whichever binary links this (so
// `-X main.Version` etc. keep working unchanged); the shim passes them
// in here.
type BuildInfo struct {
	Version        string
	CommitId       string
	BuildTimestamp string
	InstallMethod  string
	// Chassis is the embedded open-core pin for a wrapping distribution
	// (e.g. txco-saas stamps the core pseudo-version here while
	// Version/CommitId describe the overlay build). Empty for open-core.
	Chassis string
}

// Run is the full chassis boot. It returns a process exit code; the
// caller's main does the single os.Exit so deferred cleanup runs on the
// normal-shutdown path. Fatal config/db errors still exit in place via
// log.Fatalf / logger.Fatal exactly as before.
func Run(bi BuildInfo) int {
	// A detached job's wrapper (chassis/workspace/detach): `txco __job <dir>`.
	// First of all, before the room alias and any configuration: the wrapper
	// reads nothing but its job's directory.
	if len(os.Args) >= 3 && os.Args[1] == detach.HiddenCommand {
		return detach.RunJob(os.Args[2])
	}

	// `thanks` is the same binary as `txco`, dispatched by argv[0] into room
	// mode: `thanks <args>` becomes `txco room <args>`. The second name is a
	// symlink/hardlink (Homebrew bin.install_symlink, the installer's `ln -sf`),
	// so there's one binary to build and ship.
	os.Args = roomAlias(os.Args)

	semver := fmt.Sprintf("%s+%s", bi.Version, bi.CommitId) // set via ldflag at build time

	// Surface the ldflag-injected build identity to the CLI surface BEFORE
	// dispatch so `txco --version` / `txco help` (logo line) can read it.
	// cli.BuildInfo is a structural mirror of this type — separate to avoid
	// an import cycle (chassis/app imports chassis/cli).
	cli.Build = cli.BuildInfo{
		Version:        bi.Version,
		CommitId:       bi.CommitId,
		BuildTimestamp: bi.BuildTimestamp,
		InstallMethod:  bi.InstallMethod,
		Chassis:        bi.Chassis,
	}

	// CLI subcommand dispatch (txco init / apply / diff / help). Runs before
	// config.Load so the server flag namespace doesn't collide with the
	// subcommands. Falls through to server boot for `serve` or no subcommand.
	if status, ok := cli.Dispatch(os.Args, os.Stdout, os.Stderr); ok {
		return status
	}

	// If args[1] is "serve", drop it so config.Load's pflag parser doesn't
	// see it as a stray positional arg.
	if len(os.Args) >= 2 && os.Args[1] == "serve" {
		os.Args = append([]string{os.Args[0]}, os.Args[2:]...)
	}

	// When this node started, for --restart-to-recover's minimum time up.
	started := time.Now()

	// load in our runtime config
	conf, err := config.Load()
	if err != nil {
		log.Fatalf("Unknown command line option %v", err)
	}

	// Stamp the build identity onto the config so server surfaces (admin
	// /healthz JSON) can report it. Kept off chassis/cli to avoid an import
	// cycle (files under chassis/cli import chassis/server).
	conf.Build = config.BuildIdentity{
		Version:        bi.Version,
		Commit:         bi.CommitId,
		Chassis:        bi.Chassis,
		BuildTimestamp: bi.BuildTimestamp,
		InstallMethod:  bi.InstallMethod,
	}

	// setup logger
	logger, err := logging.NewForConfig(&conf)
	if err != nil {
		log.Fatalf("Log Setup Error %v", err)
	}

	// server or repl?
	if conf.Repl {
		logger.Info("-repl mode-", zap.String("v", semver), zap.String("build", bi.BuildTimestamp), zap.String("fqdn", conf.Fqdn))
		repl.Start(os.Stdin, os.Stdout)
		return 0
	}
	logger.Info("-starting thanks computer chassis-", zap.String("v", semver), zap.String("build", bi.BuildTimestamp), zap.String("fqdn", conf.Fqdn))

	// Main context. OTel resource attributes (env, host, version) are set on
	// the SDK Resource in metrics.New, so they don't need to ride on context.
	// Cancellable so background watchers (dbcache.Watch) can be torn down on
	// shutdown via the same propagation server.Start uses.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = context.WithValue(ctx, config.CtxKeyVersion, semver)

	// Migrations are read from the on-disk DbSchemaDir if it exists, else
	// from the schemas embedded into the binary at build time. This means
	// `txco serve` (and `txco dev`) work from any working directory without
	// needing the repo checkout on disk.
	schemaFS, schemaBase, schemaSrc := selectSchemaSource(conf.DbSchemaDir)
	logger.Info("db schema source", zap.String("source", schemaSrc))

	// Fleet split-brain guard (data-platform 2.7 / migration B4): a node that
	// bootstraps from a shared snapshot is a fleet member and MUST use the
	// shared redis KV — falling back to node-local boltdb silently diverges
	// (driplit's primary mutable store lives in the shared KV). Fail loudly
	// here, BEFORE the expensive snapshot download. Keyed off the raw
	// SnapshotBootstrapRef (not bootstrapWanted, which is zeroed below for
	// Postgres-runtime nodes that are still fleet members). Scoped to
	// bootstrapped nodes, so single-node/dev (boltdb default) are unchanged.
	if conf.SnapshotBootstrapRef != "" && conf.KVStore != redisstore.StoreName {
		logger.Fatal("snapshot-bootstrapped node requires a shared KV backend",
			zap.String("kvstore", conf.KVStore),
			zap.String("hint", "set TXCO_KVSTORE=redis — this node bootstraps from a shared snapshot; node-local boltdb would diverge from the fleet"))
	}

	// Fleet bootstrap (off by default). If a snapshot ref is configured
	// AND the runtime DB is fresh, restore it BEFORE open/migrate using
	// the safe path: verify → restore into a temp DB → migrate that temp
	// DB → sanity-check → atomic rename into place. A non-fresh DB is left
	// untouched (no silent downgrade — use `txco snapshot import --force`).
	// Empty ref ⇒ this whole block is skipped and boot is byte-for-byte
	// unchanged from single-node. A postgres:// runtime DSN also skips it:
	// snapshot restore is a SQLite-file operation (temp-file restore →
	// sanity-check → atomic rename) with no Postgres analogue — a shared
	// Postgres runtime bootstraps simply by opening the pool and migrating.
	bootstrapWanted := conf.SnapshotBootstrapRef != ""
	if bootstrapWanted && registry.DialectForDSN(conf.DbRuntimeDsn) != registry.SQLite {
		logger.Info("snapshot bootstrap skipped — runtime DSN is Postgres (restore is a SQLite-file op; a shared Postgres runtime bootstraps by migrating the store)",
			zap.String("ref", conf.SnapshotBootstrapRef))
		bootstrapWanted = false
	}
	if bootstrapWanted {
		runtimeDBPath := strings.TrimPrefix(conf.DbRuntimeDsn, "file:")
		if !snapshot.IsFresh(runtimeDBPath) {
			logger.Info("snapshot bootstrap skipped — runtime DB not fresh (use `txco snapshot import --force` to replace)",
				zap.String("ref", conf.SnapshotBootstrapRef))
		} else {
			astore, aerr := artifact.Open(conf.ArtifactStore, artifact.StoreConfig{
				FileDir: conf.ArtifactStoreFileDir,
			})
			if aerr != nil {
				logger.Fatal("snapshot bootstrap: artifact store", zap.String("err", aerr.Error()))
			}
			data, manBytes, gerr := astore.Get(ctx, conf.SnapshotBootstrapRef)
			if gerr != nil {
				logger.Fatal("snapshot bootstrap: fetch artifact",
					zap.String("ref", conf.SnapshotBootstrapRef), zap.String("err", gerr.Error()))
			}
			var man snapshot.Manifest
			if jerr := json.Unmarshal(manBytes, &man); jerr != nil {
				logger.Fatal("snapshot bootstrap: bad manifest",
					zap.String("ref", conf.SnapshotBootstrapRef), zap.String("err", jerr.Error()))
			}
			migrateFn := func(dbPath string) error {
				mdb := openSQLiteOrDie(logger, "file:"+dbPath, "runtime-bootstrap")
				defer mdb.Close()
				applyMigrationsOrDie(ctx, logger, mdb, registry.SQLite, schemaFS,
					path.Join(schemaBase, "runtime"), "txco-db-changeset-runtime", "runtime")
				return nil
			}
			if berr := snapshot.Bootstrap(data, man, runtimeDBPath, migrateFn, false); berr != nil {
				logger.Fatal("snapshot bootstrap failed",
					zap.String("ref", conf.SnapshotBootstrapRef), zap.String("err", berr.Error()))
			}
			logger.Info("snapshot bootstrap applied",
				zap.String("ref", conf.SnapshotBootstrapRef),
				zap.Uint64("control_version", man.ControlVersion),
				zap.String("db_migration_version", man.DBMigrationVersion))
		}
	}

	// runtime.db is opened on every chassis. It carries the content the
	// runtime reads from (via dbcache) plus the tenants table for
	// hostname routing on the data plane. A file: DSN is the historical
	// local SQLite (byte-for-byte unchanged); a postgres:// DSN selects the
	// shared runtime store for the cloud service, riding the same dialect
	// seam as auth/scheduled. The Postgres runtime schema is supplied by the
	// cloud overlay (runtimeSchemaSource) — open-core embeds only the SQLite
	// tree, and the dbcache read mirror is re-sourced from the store by the
	// overlay's registered loader (see dbcache.RegisterLoader).
	runtimeDB, runtimeDialect := openSharedDBOrDie(logger, conf.DbRuntimeDsn, "runtime")
	defer runtimeDB.Close()
	runtimeSchemaFS, runtimeSchemaRoot := runtimeSchemaSource(schemaFS, schemaBase, runtimeDialect, logger)
	applyMigrationsOrDie(ctx, logger, runtimeDB, runtimeDialect, runtimeSchemaFS,
		runtimeSchemaRoot, "txco-db-changeset-runtime", "runtime")

	// Per-tenant secret store. Auto-minted on first boot at the
	// configured path (default: ./chassis/data/secrets/txco-master.key,
	// matching the runtime DB pattern). Set SecretMasterKeyPath=""
	// in the config to opt out entirely — that's the library /
	// embedder escape hatch for chassis instances that want the
	// feature off.
	//
	// First-mint is logged loudly (back-this-up obligation); load
	// failure (malformed file, bad perms) WARNs and leaves the
	// resolver nil so the chassis still boots — any op with `secrets`
	// in its WITH clause then fails loud with `secret_store_unavailable`
	// rather than silently no-op.
	//
	// See internal docs/todo-secret-store.md §3 + docs/runbook-secret-store.md.
	var secretsResolver *secrets.Resolver
	var secretsStore *secrets.Store
	var mirrorSnap func() *sql.DB // dbcache mirror getter; assigned after dbc is built
	if conf.SecretMasterKeyPath != "" || conf.SecretMasterKeyB64 != "" {
		// A fleet-shared inline key (TXCO_SECRET_MASTER_KEY_B64) takes
		// precedence over the per-node auto-minted file: it's what makes
		// fleet-synced secrets decryptable on every node. Single-node
		// deployments leave it unset and keep the file key.
		var mk secrets.MasterKeyProvider
		var mkErr error
		mkSource := conf.SecretMasterKeyPath
		if conf.SecretMasterKeyB64 != "" {
			mk, mkErr = secrets.NewInlineMasterKey(conf.SecretMasterKeyB64)
			mkSource = "inline:TXCO_SECRET_MASTER_KEY_B64"
		} else {
			mk, mkErr = secrets.LoadOrMintFileMasterKey(conf.SecretMasterKeyPath, func(path string) {
				logger.Info("secret store: minted new master key — BACK THIS UP; losing it makes every stored secret unrecoverable",
					zap.String("path", path))
			})
		}
		if mkErr != nil {
			logger.Warn("secret store disabled: master key load failed",
				zap.String("source", mkSource),
				zap.String("err", mkErr.Error()))
			ready.Down("secret store", mkErr.Error(), nil) // the key: a restart wouldn't fix it
		} else {
			store := secrets.NewStoreWithDialect(runtimeDB, mk, registry.DialectForDSN(conf.DbRuntimeDsn))
			secretsStore = store
			// Slug→id lookup for the processor splice (PR 3), which has
			// the tenant SLUG pinned on context but needs the tenant_id
			// (hxid) to query the secret store. A covered point read —
			// served from the in-memory mirror (mirrorSnap is assigned
			// once the dbcache exists below; boot is single-threaded
			// until Serve, and this closure only runs per request). On a
			// Postgres runtime the authoritative read was a WAN round
			// trip on every secret-using op. The runtime-DB fallback
			// covers a nil/not-yet-built mirror.
			slugToID := func(ctx context.Context, slug string) (string, error) {
				db, dia := runtimeDB, runtimeDialect
				if mirrorSnap != nil {
					if s := mirrorSnap(); s != nil {
						db, dia = s, registry.SQLite // the mirror is always SQLite
					}
				}
				var id string
				err := db.QueryRowContext(ctx,
					dia.Rebind(`SELECT tenant_id FROM tenants WHERE slug = ? AND revoked_at IS NULL`),
					slug).Scan(&id)
				if err != nil {
					return "", fmt.Errorf("tenant slug %q not found: %w", slug, err)
				}
				return id, nil
			}
			secretsResolver = secrets.NewResolver(store, slugToID)
			logger.Info("secret store enabled",
				zap.String("source", mkSource),
				zap.Int("key_version", mk.Version()))
		}
	}

	// auth.db holds two planes. The ACCOUNT plane (actors, keys, memberships,
	// sessions, invitations) belongs to the admin personality: data-plane-only
	// chassis never open it for that, and `authDB` stays nil there — several
	// things read that nil as "no account plane on this node" (the
	// control-event applier skips auth-row events on it). An HA control plane
	// points --db-auth-dsn at a shared Postgres so every replica sees the same
	// actors/keys/memberships/sessions.
	var authDB *sql.DB
	authDialect := registry.SQLite
	if strings.Contains(conf.Personalities, "admin") {
		authDB, authDialect = openAuthDBOrDie(logger, conf.DbAuthDsn)
		defer authDB.Close()
		applyMigrationsOrDie(ctx, logger, authDB, authDialect, schemaFS,
			authSchemaRoot(schemaBase, authDialect), "txco-db-changeset-auth", "auth")
	} else {
		logger.Info("auth.db account plane not opened — admin personality not active",
			zap.String("personalities", conf.Personalities))
	}

	// The STACK plane (users, principal bindings, credentials — chassis/authn)
	// lives in the same database but belongs to every node: txco://user/* and
	// txco://credential/* run wherever a stack runs, and the protocol heads
	// authenticate against it. It gets its own handle, deliberately NOT
	// `authDB`, so opening it changes nothing about the account plane above.
	//
	// With the admin personality it shares the pool already open. Without, it
	// is one store among several: a node that cannot open it keeps serving —
	// the identity ops answer `txco_user_disabled`, and DNS or a web request
	// that never touches a user is unaffected.
	var identityStore *authn.Store
	if authDB != nil {
		identityStore = authn.NewStore(authDB, authDialect)
	} else if db, dialect, err := openIdentityDB(ctx, logger, conf.DbAuthDsn, schemaFS, schemaBase); err != nil {
		logger.Warn("identity store not opened on this node: txco://user/* and txco://credential/* answer txco_user_disabled until restart",
			zap.String("dsn", config.RedactDSN(conf.DbAuthDsn)), zap.String("err", err.Error()))
		ready.Down("identity store", err.Error(), func(ctx context.Context) error {
			db, _, err := openIdentityDB(ctx, logger, conf.DbAuthDsn, schemaFS, schemaBase)
			if err == nil {
				_ = db.Close()
			}
			return err
		})
	} else {
		defer db.Close()
		identityStore = authn.NewStore(db, dialect)
	}

	// scheduled_events DB — the durable queue the `scheduled` personality
	// polls + claims and that txco://schedule writes to. Two reasons to open
	// it, and they are separate (openScheduledStore):
	//
	//   - this node POLLS: the scheduled personality is active. A failure to
	//     open is fatal, as before.
	//   - this node only ENQUEUES: no scheduled personality, but the store is
	//     a shared one (--scheduled-store other than the bundled sqlite), so a
	//     row written here is fired by the nodes that do poll. This is the
	//     admin plane: `txco inspect` runs a tenant's rules there, and a rule's
	//     txco://schedule must reach the fleet's table. A failure to open is
	//     logged and the op answers txco_schedule_disabled; a control plane
	//     does not refuse to boot over it.
	//
	// The bundled sqlite store is a file local to this node: without the
	// poller nothing would ever read it, so it stays closed and
	// txco://schedule says so instead of writing rows nobody fires.
	var scheduledStore *scheduled.Store
	switch open, polls := openScheduledStore(conf.Personalities, conf.ScheduledStore); {
	case open:
		st, serr := scheduled.Open(conf.ScheduledStore, scheduled.Config{DBPath: conf.ScheduledDBPath})
		switch {
		case serr == nil:
			defer st.Close()
			scheduledStore = st
			if !polls {
				logger.Info("scheduled store open for enqueue only — this node does not poll it",
					zap.String("store", conf.ScheduledStore), zap.String("personalities", conf.Personalities))
			}
		case polls:
			logger.Fatal("scheduled store open failed",
				zap.String("store", conf.ScheduledStore), zap.String("err", serr.Error()))
		default:
			logger.Error("scheduled store open failed — txco://schedule is disabled on this node",
				zap.String("store", conf.ScheduledStore), zap.String("err", serr.Error()))
			ready.Down("scheduled store", serr.Error(), reopens(func() (*scheduled.Store, error) {
				return scheduled.Open(conf.ScheduledStore, scheduled.Config{DBPath: conf.ScheduledDBPath})
			}))
		}
	default:
		logger.Info("skipping scheduled store open — scheduled personality not active and the store is node-local",
			zap.String("store", conf.ScheduledStore), zap.String("personalities", conf.Personalities))
	}

	// Source-watcher store: the tenant_sources table lives IN the shared
	// runtime DB (its cursor/claim must go where the authoritative writes go),
	// so this is just a façade over runtimeDB — no separate DSN, no backend
	// registry. Built unconditionally: the SOURCES/ materializer reconciles it
	// on the admin (activation-origin) node even where the 'source' poller
	// personality is not running.
	sourceStore := chsource.NewStore(runtimeDB, runtimeDialect)

	// Workspace identity store: the workspaces table lives IN the shared
	// runtime DB for the same reason (identity is runtime state). A façade
	// over runtimeDB; the processor's workspace Manager consults it on first
	// use of a (tenant, stack, name) and the overlay reaper scans it.
	workspaceStore := workspace.NewStore(runtimeDB, runtimeDialect)

	// IMAP mailbox index — the durable store the `imap` personality serves
	// and txco://imap/* write to. Own file (never the runtime DB: the
	// dbcache watcher reloads the mirror on every runtime-file write, and a
	// mailbox index is written on every \Seen). Opened when the head is on
	// (fatal on failure: there the store is the product) OR when
	// --imap-store names a shared backend (warn-and-continue: every node
	// then projects into the one index the head serves, and a node whose
	// open failed answers txco_imap_disabled until restart — the vector
	// store's posture). A per-node sqlite index on a node without the head
	// would be a write-only black hole, so that combination stays closed.
	var imapStore *chimap.Store
	if open, fatal := imapStoreMode(conf.Personalities, conf.IMAPStore); open {
		st, ierr := chimap.Open(conf.IMAPStore, chimap.Config{DBPath: conf.IMAPDBPath})
		switch {
		case ierr != nil && fatal:
			logger.Fatal("imap store open failed",
				zap.String("store", conf.IMAPStore), zap.String("err", ierr.Error()))
		case ierr != nil:
			logger.Warn("imap store open failed; txco://imap/* answer txco_imap_disabled on this node until restart",
				zap.String("store", conf.IMAPStore), zap.String("err", ierr.Error()))
			ready.Down("imap store", ierr.Error(), reopens(func() (*chimap.Store, error) {
				return chimap.Open(conf.IMAPStore, chimap.Config{DBPath: conf.IMAPDBPath})
			}))
		default:
			defer st.Close()
			imapStore = st
			logger.Info("imap store opened", zap.String("store", conf.IMAPStore), zap.Bool("head", fatal))
		}
	} else {
		logger.Info("skipping imap store open — imap personality not active and --imap-store=sqlite",
			zap.String("personalities", conf.Personalities))
	}

	// Calendar index — the durable store the `calendar` personality serves
	// (CalDAV + ICS feeds) and txco://calendar/* write to. Same posture as the
	// IMAP index: its own file, opened when the head is on (fatal on failure)
	// or when --calendar-store names a shared backend (warn-and-continue).
	var calendarStore *chcal.Store
	if open, fatal := calendarStoreMode(conf.Personalities, conf.CalendarStore); open {
		st, cerr := chcal.Open(conf.CalendarStore, chcal.Config{DBPath: conf.CalendarDBPath})
		switch {
		case cerr != nil && fatal:
			logger.Fatal("calendar store open failed",
				zap.String("store", conf.CalendarStore), zap.String("err", cerr.Error()))
		case cerr != nil:
			logger.Warn("calendar store open failed; txco://calendar/* answer txco_calendar_disabled on this node until restart",
				zap.String("store", conf.CalendarStore), zap.String("err", cerr.Error()))
			ready.Down("calendar store", cerr.Error(), reopens(func() (*chcal.Store, error) {
				return chcal.Open(conf.CalendarStore, chcal.Config{DBPath: conf.CalendarDBPath})
			}))
		default:
			defer st.Close()
			calendarStore = st
			logger.Info("calendar store opened", zap.String("store", conf.CalendarStore), zap.Bool("head", fatal))
		}
	} else {
		logger.Info("skipping calendar store open — calendar personality not active and --calendar-store=sqlite",
			zap.String("personalities", conf.Personalities))
	}

	// Contacts index — the calendar index's sibling for the `contacts`
	// personality (CardDAV) and txco://contacts/*. Same posture.
	var contactsStore *chcon.Store
	if open, fatal := contactsStoreMode(conf.Personalities, conf.ContactsStore); open {
		st, cerr := chcon.Open(conf.ContactsStore, chcon.Config{DBPath: conf.ContactsDBPath})
		switch {
		case cerr != nil && fatal:
			logger.Fatal("contacts store open failed",
				zap.String("store", conf.ContactsStore), zap.String("err", cerr.Error()))
		case cerr != nil:
			logger.Warn("contacts store open failed; txco://contacts/* answer txco_contacts_disabled on this node until restart",
				zap.String("store", conf.ContactsStore), zap.String("err", cerr.Error()))
			ready.Down("contacts store", cerr.Error(), reopens(func() (*chcon.Store, error) {
				return chcon.Open(conf.ContactsStore, chcon.Config{DBPath: conf.ContactsDBPath})
			}))
		default:
			defer st.Close()
			contactsStore = st
			logger.Info("contacts store opened", zap.String("store", conf.ContactsStore), zap.Bool("head", fatal))
		}
	} else {
		logger.Info("skipping contacts store open — contacts personality not active and --contacts-store=sqlite",
			zap.String("personalities", conf.Personalities))
	}

	// Drive: the mutable document store the `webdav` personality serves and
	// txco://drive/* write to. Two backends — the INDEX (--drive-store, the
	// DAV siblings' posture: own sqlite file with the head, a shared backend
	// everywhere) and the OBJECT store for bytes (--drive-objects: a
	// directory, or the overlay's S3). Mutation events go through the
	// scheduled store when this node has one: written INSIDE the drive
	// transaction when both stores are the same database (probed here, not
	// inferred from DSN strings), after commit otherwise.
	var driveStore *chdrive.Store
	if open, fatal := driveStoreMode(conf.Personalities, conf.DriveStore); open {
		objects, oerr := chdrive.OpenObjects(conf.DriveObjects, chdrive.ObjectsConfig{FileDir: conf.DriveObjectsFileDir})
		var st *chdrive.Store
		derr := oerr
		if derr == nil {
			st, derr = chdrive.Open(conf.DriveStore, chdrive.Config{DBPath: conf.DriveDBPath, Objects: objects})
		}
		switch {
		case derr != nil && fatal:
			logger.Fatal("drive store open failed",
				zap.String("store", conf.DriveStore), zap.String("objects", conf.DriveObjects), zap.String("err", derr.Error()))
		case derr != nil:
			logger.Warn("drive store open failed; txco://drive/* answer txco_drive_disabled on this node until restart",
				zap.String("store", conf.DriveStore), zap.String("objects", conf.DriveObjects), zap.String("err", derr.Error()))
			ready.Down("drive store", derr.Error(), reopens(func() (*chdrive.Store, error) {
				objects, err := chdrive.OpenObjects(conf.DriveObjects, chdrive.ObjectsConfig{FileDir: conf.DriveObjectsFileDir})
				if err != nil {
					return nil, err
				}
				return chdrive.Open(conf.DriveStore, chdrive.Config{DBPath: conf.DriveDBPath, Objects: objects})
			}))
		default:
			defer st.Close()
			st.SetLimits(chdrive.Limits{
				MaxFileBytes:       int64(conf.DriveMaxFileBytes),
				MaxCollectionBytes: int64(conf.DriveMaxCollectionBytes),
				MaxResources:       int64(conf.DriveMaxResources),
				MaxHistorySeconds:  int64(conf.DriveHistoryMax),
				MaxHistoryBytes:    int64(conf.DriveHistoryMaxBytes),
			})
			st.SetSinkErrorHandler(func(m chdrive.Mutation, err error) {
				logger.Warn("drive mutation event not enqueued (the mutation stands)",
					zap.String("event", m.Event), zap.String("resource_id", m.ResourceID), zap.String("err", err.Error()))
			})
			sinkMode := "none"
			if scheduledStore != nil {
				transactional := driveSinkTransactional(ctx, conf, st)
				st.SetSink(scheduledsink.New(scheduledStore, transactional))
				sinkMode = "post-commit"
				if transactional {
					sinkMode = "transactional"
				} else if conf.DriveStore != "sqlite" {
					logger.Warn("drive events are enqueued after commit, not with it — --drive-store and --scheduled-store are not the same database; a crash between the two loses the event",
						zap.String("drive_store", conf.DriveStore), zap.String("scheduled_store", conf.ScheduledStore))
				}
			}
			driveStore = st
			logger.Info("drive store opened", zap.String("store", conf.DriveStore), zap.String("objects", objects.Name()),
				zap.Bool("head", fatal), zap.String("events", sinkMode))
		}
	} else {
		logger.Info("skipping drive store open — webdav personality not active and --drive-store=sqlite",
			zap.String("personalities", conf.Personalities))
	}
	// Git index: a tenant's repositories, their objects' ids and their refs
	// (chassis/gitstore); the objects' content is in the filecas store. Open
	// on a node running the `git` head (fatal there: a head without its
	// index serves nothing) or when the backend is shared, so txco://repo/*
	// on any node project into the one index the head serves. Own file,
	// never the runtime DB.
	var gitStore *gitstore.Store
	if open, fatal := gitStoreMode(conf.Personalities, conf.GitStore); open {
		st, gerr := gitstore.Open(conf.GitStore, gitstore.Config{DBPath: conf.GitDBPath})
		switch {
		case gerr != nil && fatal:
			logger.Fatal("git store open failed", zap.String("store", conf.GitStore), zap.String("err", gerr.Error()))
		case gerr != nil:
			logger.Warn("git store open failed; txco://repo/* answer txco_repo_disabled on this node until restart",
				zap.String("store", conf.GitStore), zap.String("err", gerr.Error()))
			ready.Down("git store", gerr.Error(), reopens(func() (*gitstore.Store, error) {
				return gitstore.Open(conf.GitStore, gitstore.Config{DBPath: conf.GitDBPath})
			}))
		default:
			defer st.Close()
			gitStore = st
			logger.Info("git store opened", zap.String("store", conf.GitStore), zap.Bool("head", fatal))
		}
	} else {
		logger.Info("skipping git store open — git personality not active and --git-store=sqlite",
			zap.String("personalities", conf.Personalities))
	}
	// IPP store: one row per printer (txco://ipp/printer) and one per print
	// job (receiving → committed → delivered). Only a node running the `ipp`
	// head opens it, and there it is fatal: a printer that cannot record a
	// job must not accept one. On any other node txco://ipp/printer answers
	// txco_ipp_disabled — register printers from a rule that runs where the
	// head does (the web tier, which serves it). Own file, never the runtime
	// DB (a job row is written
	// several times per print; the dbcache watcher reloads the whole mirror
	// on any runtime-file write). Documents are not stored here: they stream
	// into the file CAS.
	var ippStore *chipp.Store
	if conf.HasPersonality("ipp") {
		st, ierr := chipp.Open(conf.IPPStore, chipp.Config{DBPath: conf.IPPDBPath})
		if ierr != nil {
			logger.Fatal("ipp job store open failed", zap.String("store", conf.IPPStore), zap.String("err", ierr.Error()))
		}
		defer st.Close()
		ippStore = st
		logger.Info("ipp job store opened", zap.String("store", conf.IPPStore))
	}
	// Notebook store — the append-only record behind txco://notebook/*.
	// Own file (never the runtime DB: the dbcache watcher reloads the
	// mirror on every runtime-file write, and a notebook is written on
	// every append). Opened on every node — the ops are the product; there
	// is no head personality to gate on. The bundled sqlite file failing to
	// open is fatal (a local path problem); a shared backend failing is
	// warn-and-continue, and txco://notebook/* answer
	// txco_notebook_disabled on this node until restart — the vector
	// store's posture.
	var notebookStore *chnotebook.Store
	if st, nerr := chnotebook.Open(conf.NotebookStore, chnotebook.Config{DBPath: conf.NotebookDBPath}); nerr != nil {
		if conf.NotebookStore == "sqlite" {
			logger.Fatal("notebook store open failed",
				zap.String("store", conf.NotebookStore), zap.String("err", nerr.Error()))
		}
		logger.Warn("notebook store open failed; txco://notebook/* answer txco_notebook_disabled on this node until restart",
			zap.String("store", conf.NotebookStore), zap.String("err", nerr.Error()))
		ready.Down("notebook store", nerr.Error(), reopens(func() (*chnotebook.Store, error) {
			return chnotebook.Open(conf.NotebookStore, chnotebook.Config{DBPath: conf.NotebookDBPath})
		}))
	} else {
		defer st.Close()
		st.SetLimits(chnotebook.Limits{
			MaxDataBytes: conf.NotebookMaxEntryBytes,
			MaxReadLimit: conf.NotebookMaxReadRows,
			MaxTTL:       time.Duration(conf.NotebookMaxTTL) * time.Second,
		})
		notebookStore = st
		logger.Info("notebook store opened", zap.String("store", conf.NotebookStore))
	}
	// State store (txco://state/* + the 'state' personality). imap's posture:
	// the bundled per-node sqlite file opens only with the personality (a
	// transition committed on a node with no dispatcher would never be
	// presented, so the ops answer txco_state_disabled there instead); a
	// shared backend opens on every node, so any node's stack can create and
	// transition records that the dispatching nodes present.
	var stateStore *chstate.Store
	if open, fatal := stateStoreMode(conf.Personalities, conf.StateStore); open {
		st, serr := chstate.Open(conf.StateStore, chstate.Config{DBPath: conf.StateDBPath})
		switch {
		case serr != nil && fatal:
			logger.Fatal("state store open failed",
				zap.String("store", conf.StateStore), zap.String("err", serr.Error()))
		case serr != nil:
			logger.Warn("state store open failed; txco://state/* answer txco_state_disabled on this node until restart",
				zap.String("store", conf.StateStore), zap.String("err", serr.Error()))
			ready.Down("state store", serr.Error(), reopens(func() (*chstate.Store, error) {
				return chstate.Open(conf.StateStore, chstate.Config{DBPath: conf.StateDBPath})
			}))
		default:
			defer st.Close()
			st.SetMaxDataBytes(conf.StateMaxDataBytes)
			stateStore = st
			logger.Info("state store opened", zap.String("store", conf.StateStore), zap.Bool("dispatcher", fatal))
		}
	} else {
		logger.Info("skipping state store open — state personality not active and --state-store=sqlite",
			zap.String("personalities", conf.Personalities))
	}
	// Two DAV heads on one prefix would leave the second unreachable; say so
	// at boot instead.
	davPrefixes := map[string]string{} // cleaned prefix → flag that claimed it
	for _, h := range []struct{ personality, flag, prefix string }{
		{"calendar", "--calendar-path-prefix", conf.CalendarPathPrefix},
		{"contacts", "--contacts-path-prefix", conf.ContactsPathPrefix},
		{"webdav", "--drive-path-prefix", conf.DrivePathPrefix},
		{"git", "--git-path-prefix", conf.GitPathPrefix},
	} {
		if !conf.HasPersonality(h.personality) {
			continue
		}
		p := strings.TrimSuffix(strings.TrimSpace(h.prefix), "/")
		if other, dup := davPrefixes[p]; dup {
			logger.Fatal(other+" and "+h.flag+" must differ", zap.String("prefix", h.prefix))
		}
		davPrefixes[p] = h.flag
	}

	logger.Info("db setup") // feedback here proved helpful in debugging file locking for db

	// Setup read-only db cache. The cache dumps THROUGH the chassis's
	// own runtime *sql.DB handle (not by re-opening the file) so its
	// dump doesn't race against this same handle's WAL/shm state on
	// reload — see chassis/dbcache.DbCache.Source.
	var dbc *dbcache.DbCache
	dbc, err = dbcache.New(conf, logger, ctx, runtimeDB)
	if err != nil {
		logger.Fatal("db cache new error", zap.String("err", err.Error()))
	}

	// Trusted system opstacks (_-prefixed, chassis-local). Loaded from
	// the embedded default plus an optional operator-controlled dir.
	// The OnReload hook re-applies the overlay after every dbcache
	// rebuild (Reload dumps runtime.db into a fresh :memory: DB and
	// would otherwise drop the system ops). Set BEFORE the first
	// Reload so the initial snapshot already carries _sys/boot.
	sysCfg := sysops.Config{Dir: conf.SystemOpstacksDir}
	sysLoader, sysErr := sysops.Load(sysCfg)
	if sysErr != nil {
		logger.Fatal("system opstacks load error", zap.String("err", sysErr.Error()))
	}
	if sysLoader.BootOpCount() == 0 {
		logger.Error("no _sys/boot ops loaded — unrouted requests will fall to the bare 404 safety net; check --system-opstacks-dir or the embedded bundle")
	}
	var sysMu sync.Mutex
	activeSys := sysLoader
	dbc.OnReload = func(db *sql.DB) error {
		sysMu.Lock()
		l := activeSys
		sysMu.Unlock()
		return l.Apply(db)
	}

	if err = dbc.Reload(); err != nil {
		logger.Fatal("db cache load error", zap.String("err", err.Error()))
	}
	go dbc.Watch()

	// Late-bind the mirror to the secrets wiring above (the dbcache didn't
	// exist when the resolver was built; boot stays single-threaded until
	// Serve). The reload hook flushes the store's encrypted-materialize
	// cache so secret writes from OTHER nodes — which always arrive via the
	// control feed and trigger a reload — invalidate within a poll cycle.
	mirrorSnap = dbc.Snapshot
	if secretsStore != nil {
		prevOnReload := dbc.OnReload
		dbc.OnReload = func(db *sql.DB) error {
			secretsStore.FlushMaterializeCache()
			if prevOnReload != nil {
				return prevOnReload(db)
			}
			return nil
		}
	}

	// Hot-reload of system opstacks is dev-only (txco serve stays
	// static after boot). txco dev sets --system-opstacks-watch.
	if conf.SystemOpstacksWatch {
		sysops.Watch(ctx, sysCfg, logger, func(nl *sysops.Loader) error {
			sysMu.Lock()
			activeSys = nl
			sysMu.Unlock()
			dbc.Mu.Lock()
			defer dbc.Mu.Unlock()
			err := nl.Apply(dbc.Db)
			// In-place write to the LIVE snapshot: bump the generation
			// so pointer-identical derived caches (processor ops index)
			// rebuild. Bump even on a partial-apply error — some rows
			// may have landed.
			dbc.BumpGen()
			return err
		})
		logger.Info("system opstacks hot-reload enabled", zap.String("dir", conf.SystemOpstacksDir))
	}

	// Setup KeyValue Store. The KV backends self-register via their
	// init() on import; each takes a backend-specific config. boltdb
	// (default) is an embedded on-disk store; redis is a shared networked
	// store. Switch via --kvstore. The op-writable KV (txco://kv/*) uses this.
	var kvCfg valkeyrie.Config
	switch conf.KVStore {
	case redisstore.StoreName:
		// A bare host:port stays as-is (plaintext, password from
		// TXCO_KVSTORE_PASSWORD); a redis://|rediss:// URL is parsed for
		// userinfo/db/TLS. The addr is rewritten to the bare host:port BEFORE
		// the boot-probe logs it below, so a rediss:// token never reaches logs.
		if len(conf.KVStoreAddrs) == 0 {
			logger.Fatal("TXCO_KVSTORE=redis requires TXCO_KVSTORE_ADDRS")
		}
		rc, addr, rerr := redisConfigFromAddr(conf.KVStoreAddrs[0], conf.KVStorePassword)
		if rerr != nil {
			logger.Fatal("invalid TXCO_KVSTORE_ADDRS", zap.Error(rerr))
		}
		conf.KVStoreAddrs = []string{addr}
		kvCfg = rc
	default: // boltdb (bucket-backed)
		kvCfg = &boltdb.Config{Bucket: conf.KVStoreBucket}
	}
	kv, err := valkeyrie.NewStore(ctx, conf.KVStore, conf.KVStoreAddrs, kvCfg)
	if err != nil {
		logger.Fatal("KVStore connection error", zap.String("kvstoreError", err.Error()))
	}
	// Boot visibility, consistent with the continuation/artifact/filecas/secret
	// stores. The redis backend's NewStore does NOT verify connectivity — it
	// returns a usable handle even when redis is down — so for redis we actively
	// probe. The probe is NON-FATAL: go-redis reconnects on its own, so an
	// unreachable redis is a WARN (KV ops fail until it returns), not a boot
	// failure. boltdb is a local file, so no probe is needed.
	if conf.KVStore == redisstore.StoreName {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, perr := kv.Exists(pctx, "_txc:kv:bootprobe", nil)
		cancel()
		if perr != nil {
			logger.Warn("kv store loaded but redis not reachable at boot (will reconnect)",
				zap.String("backend", conf.KVStore),
				zap.Strings("addrs", conf.KVStoreAddrs),
				zap.String("err", perr.Error()))
		} else {
			logger.Info("kv store loaded",
				zap.String("backend", conf.KVStore),
				zap.Strings("addrs", conf.KVStoreAddrs))
		}
	} else {
		logger.Info("kv store loaded", zap.String("backend", conf.KVStore))
	}

	// Start chassis Personalities
	ctx, stopWork, err := server.Start(ctx, conf, logger, server.Deps{
		KV:        kv,
		RuntimeDB: runtimeDB,
		AuthDB:    authDB,
		Dbc:       dbc,
		Secrets:   secretsResolver,
		Scheduled: scheduledStore,
		Source:    sourceStore,
		IMAP:      imapStore,
		Calendar:  calendarStore,
		Contacts:  contactsStore,
		Workspace: workspaceStore,
		Attach:    attached.NewStore(runtimeDB, runtimeDialect),
		Notebook:  notebookStore,
		Drive:     driveStore,
		IPP:       ippStore,
		Identity:  identityStore,
		State:     stateStore,
		Git:       gitStore,
	})
	if err != nil {
		// Include the underlying error so operators can see what
		// failed (missing env, unreachable broker, bad DSN, etc.)
		// instead of an opaque "stop error" with only a stacktrace.
		logger.Fatal("server.Start failed", zap.String("err", err.Error()))
	}

	// Loop and wait for any shutdown / events
	signalChannel := make(chan os.Signal, 1)
	signal.Notify(signalChannel, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP,
		syscall.SIGUSR1, syscall.SIGUSR2)

	// A node that started without part of itself, a store it couldn't
	// reach, restarts once it could start it, where its operator asked
	// for that: a supervisor then starts it again whole (chassis/ready).
	recovered := make(chan []string, 1)
	if conf.RestartToRecover {
		go ready.Watch(ctx, ready.DefaultRecovery(started, logger), func(back []string) { recovered <- back })
	}

	logger.Info("-ready-")

	code := 0
	for {
		exiting := false
		select {
		case back := <-recovered:
			logger.Warn("Restarting so this node starts whole: what it started without can be reached again",
				zap.Strings("back", back), zap.Int("exit_code", exitRestartToRecover))
			stopWork("restart to recover")
			cancel()
			exiting = true
			code = exitRestartToRecover
		case <-ctx.Done(): // server shutdown
			logger.Info("Server done")
			exiting = true
		case sig := <-signalChannel: // received OS signal
			switch sig {
			case syscall.SIGTERM, syscall.SIGINT:
				{
					logger.Info("Received signal. Shutting down.", zap.String("signal", sig.String()))
					// shut down chassis controllers and OTel exporters
					stopWork("signal")
					// cancel background watchers (dbcache.Watch et al)
					cancel()

					exiting = true
				}
			case syscall.SIGUSR1:
				// Drain: bleed this node out of its load balancer.
				// /healthz starts returning 503 and new requests get a
				// 503 + Retry-After; in-flight requests finish. SIGUSR2
				// resumes. The process keeps running until SIGTERM.
				admission.SetDraining(true)
				logger.Info("drain enabled (SIGUSR1): /healthz 503, new requests 503; SIGUSR2 to resume")
			case syscall.SIGUSR2:
				admission.SetDraining(false)
				logger.Info("drain disabled (SIGUSR2): resuming normal traffic")
			default:
				{
					// TODO: this could be used for graceful restarts?
					logger.Info("Other signal received", zap.String("signal", sig.String()))
				}
			}
		}
		if exiting {
			break
		}
	}
	return code
}

// reopens is a ready.Probe for a store that failed to open at start: it
// opens it again as the node did, and closes it.
func reopens[S interface{ Close() error }](open func() (S, error)) ready.Probe {
	return func(context.Context) error {
		st, err := open()
		if err == nil {
			_ = st.Close()
		}
		return err
	}
}

// exitRestartToRecover is the exit code of a node that stops so that its
// supervisor starts it again whole (--restart-to-recover): non-zero, so a
// supervisor that restarts only what failed restarts it. EX_TEMPFAIL.
const exitRestartToRecover = 75

// roomAlias rewrites argv so that invoking the binary as `thanks` behaves as
// `txco room`: `thanks <args>` → `txco room <args>`. Invoked as anything else
// (the normal `txco`), argv is returned unchanged. Keeping the split here means
// one binary serves both names via a symlink/hardlink.
func roomAlias(args []string) []string {
	if len(args) > 0 && filepath.Base(args[0]) == "thanks" {
		return append([]string{args[0], "room"}, args[1:]...)
	}
	return args
}

// selectSchemaSource picks where migration SQL files come from.
// Precedence: explicit on-disk DbSchemaDir (when it exists) > embedded
// schemas baked into the binary. The embedded path means a fresh `txco
// serve` (and `txco dev`) works anywhere without the repo on disk.
//
// Returns the fs.FS to read from, the base path inside it (which holds
// the `auth/` and `runtime/` subdirectories), and a short label
// describing the source (used in startup logs).
func selectSchemaSource(dbSchemaDir string) (fs.FS, string, string) {
	if dbSchemaDir != "" {
		if info, err := os.Stat(dbSchemaDir); err == nil && info.IsDir() {
			return os.DirFS(dbSchemaDir), ".", "filesystem:" + dbSchemaDir
		}
	}
	return dbschemas.FS, "schema/sqlite", "embedded"
}

// authSchemaRoot resolves the auth migration directory for the chosen
// dialect. SQLite (the default) keeps <base>/auth. Postgres swaps the
// embedded sqlite tree for the parallel postgres tree
// (schema/postgres/auth), or, for an on-disk --db-schema-dir (base
// "."), the `postgres/auth` subdir. Runtime is unaffected — it is
// always SQLite.
func authSchemaRoot(schemaBase string, d registry.Dialect) string {
	if d == registry.Postgres {
		if schemaBase == "schema/sqlite" {
			return "schema/postgres/auth"
		}
		return path.Join(schemaBase, "postgres", "auth")
	}
	return path.Join(schemaBase, "auth")
}

// runtimeSchemaSource resolves the (fs.FS, root) for the runtime migration
// set for the chosen dialect. SQLite (the default, and the only open-core
// case) uses the embedded/on-disk sqlite tree at <base>/runtime. A
// postgres:// runtime DSN uses the schema the cloud overlay registered via
// dbschemas.RegisterRuntimePostgresSchema — open-core embeds NO Postgres
// runtime schema, so if none is registered we fail closed rather than
// migrate an empty/mismatched tree over a real store. (Auth swaps trees
// inside one embed via authSchemaRoot; runtime swaps the fs.FS itself,
// because its Postgres tree lives in a different module.)
func runtimeSchemaSource(sqliteFS fs.FS, schemaBase string, d registry.Dialect, logger *zap.Logger) (fs.FS, string) {
	if d == registry.Postgres {
		pgFS, pgRoot, ok := dbschemas.RuntimePostgresSchema()
		if !ok {
			logger.Fatal("runtime DSN is postgres:// but no Postgres runtime schema is registered — this binary has no Postgres runtime support (use a file: runtime DSN, or run the cloud binary that blank-imports overlay/pgruntime)")
		}
		return pgFS, pgRoot
	}
	return sqliteFS, path.Join(schemaBase, "runtime")
}

// openSQLiteOrDie opens a SQLite file with the chassis's standard
// connection options. `kind` is a short label ("runtime" / "auth") used
// in the fatal log message so an operator hitting a permissions error
// knows which file is at fault.
//
// Connection options, why each:
//
//   - mode=rwc            — create the file on first run; standard.
//   - _journal_mode=WAL   — concurrent readers alongside one writer.
//     Default rollback-journal serializes BOTH
//     behind an EXCLUSIVE lock; under any real
//     parallelism (demo Runner's per-step seed,
//     fleet apply, parallel CLI ops) that lock
//     is a bottleneck and a 500 source. WAL
//     creates `.db-wal` + `.db-shm` files next
//     to the main `.db`; cleaned on graceful
//     shutdown.
//   - _busy_timeout=30000 — 30s patience on a busy file lock. In WAL
//     mode readers don't block writers, but only
//     ONE writer holds the commit lock at a time,
//     and the runtime DB has multiple writers (the
//     admin apply path AND the control-event
//     applier, which re-applies the node's own
//     published events). A large stack activation
//     holds the write lock across materialise +
//     N-file inserts for tens of seconds, so a
//     concurrent writer waiting behind it blew the
//     old 5s budget and surfaced as
//     "database is locked" 5xx during bulk apply.
//     30s rides through a typical large activate;
//     the rare worse case is covered by the CLI
//     apply's retry-with-backoff.
//   - _txlock=immediate  — (runtime DB only) make database/sql's BeginTx
//     issue BEGIN IMMEDIATE, so a transaction takes
//     the RESERVED write lock UP FRONT instead of
//     starting deferred and upgrading read→write on
//     its first INSERT. In WAL a lost upgrade returns
//     SQLITE_BUSY that busy_timeout CANNOT retry — the
//     instant "database is locked" 500 on
//     POST /stacks/<name>/draft. Taking RESERVED at
//     BEGIN means the second writer WAITS on the lock
//     (governed by _busy_timeout above) rather than
//     failing the upgrade. This is the driver-level
//     way to do it: an explicit `Exec("BEGIN
//     IMMEDIATE")` inside a BeginTx tx just errors
//     with "cannot start a transaction within a
//     transaction". Scoped to runtime — auth/scheduled
//     have no bulk multi-writer path.
//
// Why NOT cache=shared: shared-cache mode introduces a SECOND lock
// class — TABLE-level (SQLITE_LOCKED, error code 6) — that exists on
// top of the file-level lock and which busy_timeout does NOT retry.
// Under any real concurrency, admin writes that map the same table
// (e.g. parallel POSTs to /stacks/<name>/draft hitting `stacks`) hit
// SQLITE_LOCKED with the error text "database table is locked:
// stacks" and surface as 500s. SQLite's own docs say shared-cache is
// "discouraged"; WAL replaces its concurrency story cleanly.
//
// The WAL move also requires chassis/dbcache.Reload to dump THROUGH
// this same *sql.DB handle (via sqlite3dump.DumpDB), not to open the
// file fresh — a second uncoordinated connection in WAL mode races
// the .db-shm state and 500s on first boot. See dbcache.DbCache.Source.
// sqliteBusyTimeoutMs is the per-connection lock-wait budget (see the
// _busy_timeout note on openSQLiteOrDie). 30s so a writer rides through a large
// stack activation instead of failing with "database is locked"; the CLI
// apply's retry covers anything longer.
const sqliteBusyTimeoutMs = 30000

func openSQLiteOrDie(logger *zap.Logger, dsn, kind string) *sql.DB {
	db, err := openSQLite(dsn, kind)
	if err != nil {
		logger.Fatal("db open err",
			zap.String("kind", kind),
			zap.String("dsn", dsn),
			zap.String("dberr", err.Error()))
	}
	return db
}

// openSQLite is openSQLiteOrDie returning the error.
func openSQLite(dsn, kind string) (*sql.DB, error) {
	full := fmt.Sprintf("%s?mode=rwc&_journal_mode=WAL&_busy_timeout=%d", dsn, sqliteBusyTimeoutMs)
	if kind == "runtime" {
		// The runtime DB is the only one with concurrent writers (admin apply
		// path + the control-event applier). _txlock=immediate makes BeginTx
		// take the RESERVED lock up front so a lost read→write upgrade can't
		// return an unretryable SQLITE_BUSY; _busy_timeout then serializes the
		// writers. See the _txlock note above. Auth/scheduled (which also open
		// via this helper) have no such path, so they stay deferred.
		full += "&_txlock=immediate"
	}
	return sql.Open("sqlite3", full)
}

// Pool bounds for a shared-Postgres auth DB (HA control plane). The
// control plane is low-QPS, so a small per-replica cap keeps total
// fleet connections well under a managed-Postgres max_connections while
// leaving plenty of headroom. SQLite ignores all of this — it is only
// applied on the pgx pool.
const (
	authPGMaxOpenConns    = 10
	authPGMaxIdleConns    = 5
	authPGConnMaxIdleTime = 5 * time.Minute
	authPGConnMaxLifetime = 30 * time.Minute
	authPGPingTimeout     = 5 * time.Second
)

// openAuthDBOrDie opens the auth DB and returns its SQL dialect.
func openAuthDBOrDie(logger *zap.Logger, dsn string) (*sql.DB, registry.Dialect) {
	return openSharedDBOrDie(logger, dsn, "auth")
}

// openSharedDBOrDie opens a control-plane DB that rides the SQLite↔Postgres
// dialect seam and returns its dialect. A postgres:// (or postgresql://) DSN
// selects a shared Postgres store for an HA control plane — opened via the
// `pgx` database/sql driver, which a downstream overlay blank-imports. The
// bundled chassis never registers a database/sql Postgres driver for its
// OWN storage — SQLite stays the in-tree default and only built-in storage
// backend. (It does compile pgx as an outlet protocol client, chassis/outlet/
// postgres, which is a different thing: a stack talking to a tenant's
// database, not the chassis persisting itself.) Anything else is the historical local SQLite
// file, byte-for-byte unchanged. `kind` ("auth" / "scheduled") labels logs.
//
// The DSN is logged redacted (it may carry a Postgres password).
func openSharedDBOrDie(logger *zap.Logger, dsn, kind string) (*sql.DB, registry.Dialect) {
	db, d, err := openSharedDB(logger, dsn, kind)
	if err != nil {
		logger.Fatal("db open err",
			zap.String("kind", kind),
			zap.String("dsn", config.RedactDSN(dsn)),
			zap.String("dberr", err.Error()))
	}
	return db, d
}

// openSharedDB is openSharedDBOrDie for a caller that can carry on without
// the database: it returns the error instead of ending the process.
func openSharedDB(logger *zap.Logger, dsn, kind string) (*sql.DB, registry.Dialect, error) {
	d := registry.DialectForDSN(dsn)
	if d == registry.Postgres {
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			return nil, d, err
		}
		// Bound the pool. database/sql defaults to unlimited open
		// connections; against a shared managed Postgres, N
		// control-plane replicas each opening unbounded conns would
		// exhaust server max_connections. The admin/control plane is
		// low-QPS (operators, not end-user traffic), so a small cap is
		// ample. ConnMaxLifetime/IdleTime recycle connections so a
		// managed-PG failover or idle-timeout is picked up cleanly
		// rather than surfacing as stale-connection errors. (SQLite is
		// deliberately left untouched — historical behaviour.)
		db.SetMaxOpenConns(authPGMaxOpenConns)
		db.SetMaxIdleConns(authPGMaxIdleConns)
		db.SetConnMaxIdleTime(authPGConnMaxIdleTime)
		db.SetConnMaxLifetime(authPGConnMaxLifetime)

		// Fail fast with a clear, redacted message if the DSN is set
		// but the server is unreachable, rather than a confusing
		// mid-migration error on the first CREATE TABLE.
		pingCtx, cancel := context.WithTimeout(context.Background(), authPGPingTimeout)
		defer cancel()
		if perr := db.PingContext(pingCtx); perr != nil {
			_ = db.Close()
			return nil, d, fmt.Errorf("shared Postgres unreachable: %w", perr)
		}
		logger.Info(kind+".db on shared Postgres (HA control plane)",
			zap.String("dsn", config.RedactDSN(dsn)),
			zap.Int("max_open_conns", authPGMaxOpenConns))
		return db, d, nil
	}
	db, err := openSQLite(dsn, kind)
	return db, registry.SQLite, err
}

// openIdentityDB opens and migrates auth.db on a node WITHOUT the admin
// personality, for the stack-plane identity tables (chassis/authn). Every
// failure is returned, never fatal: see the call site.
func openIdentityDB(ctx context.Context, logger *zap.Logger, dsn string, schemaFS fs.FS, schemaBase string) (*sql.DB, registry.Dialect, error) {
	db, dialect, err := openSharedDB(logger, dsn, "auth")
	if err != nil {
		return nil, dialect, err
	}
	if err := applyMigrationsRetrying(ctx, logger, db, dialect, schemaFS,
		authSchemaRoot(schemaBase, dialect), "txco-db-changeset-auth", "auth"); err != nil {
		_ = db.Close()
		return nil, dialect, err
	}
	return db, dialect, nil
}

// applyMigrationsOrDie sweeps a per-DB migration directory once and
// brings the DB up to head. Each DB tracks its own changeset row in its
// own `varvals` table (key = changesetVar). On any failure the chassis
// fails fast — there's no recovery from a partially-applied migration.
func applyMigrationsOrDie(ctx context.Context, logger *zap.Logger, db *sql.DB,
	dialect registry.Dialect, fsys fs.FS, root, changesetVar, kind string) {
	if err := applyMigrationsRetrying(ctx, logger, db, dialect, fsys, root, changesetVar, kind); err != nil {
		logger.Fatal("db migration failed",
			zap.String("kind", kind), zap.String("dberr", err.Error()))
	}
}

// applyMigrationsRetrying runs applyMigrations, and runs it again if it fails.
//
// On a fleet every node migrates the shared Postgres databases at boot —
// the runtime DB always, and auth.db too now that the identity tables belong
// to every node. Two nodes booting together can race a new migration: both
// read the old changeset, and the loser's transaction fails (a serialization
// failure, or a duplicate from CREATE TABLE IF NOT EXISTS racing itself). By
// then the winner has committed, so the retry reads the new changeset and
// finds nothing to do. Each file is atomic with its changeset bump, so a
// re-run is always safe; a migration that is genuinely broken fails every
// attempt and the error comes back a few seconds later than it would have.
func applyMigrationsRetrying(ctx context.Context, logger *zap.Logger, db *sql.DB,
	dialect registry.Dialect, fsys fs.FS, root, changesetVar, kind string) error {
	const attempts = 3
	for i := 1; ; i++ {
		err := applyMigrations(ctx, logger, db, dialect, fsys, root, changesetVar, kind)
		if err == nil || i == attempts {
			return err
		}
		logger.Warn("db migration failed; retrying (another node may have applied it)",
			zap.String("kind", kind), zap.Int("attempt", i), zap.String("err", err.Error()))
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(i) * time.Second):
		}
	}
}

// applyMigrations is one pass of the runner, returning the error: for the
// retry above, and for a caller that can carry on without this database
// (auth.db on a node without the admin personality — openIdentityDB). Each migration file
// applies in its own transaction with its changeset bump, so a failure
// leaves the DB at the last file that fully applied, and a re-run resumes
// from there.
func applyMigrations(ctx context.Context, logger *zap.Logger, db *sql.DB,
	dialect registry.Dialect, fsys fs.FS, root, changesetVar, kind string) error {

	if dialect == nil {
		dialect = registry.SQLite
	}

	// Ensure varvals exists before we read the changeset row. This DDL
	// is portable as-is (TEXT + inline UNIQUE) across SQLite/Postgres.
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS varvals (var TEXT, val TEXT, UNIQUE(var));`,
	); err != nil {
		return fmt.Errorf("db bootstrap: %w", err)
	}

	var current int
	err := db.QueryRowContext(ctx,
		dialect.Rebind(`SELECT val FROM varvals WHERE var = ?`), changesetVar,
	).Scan(&current)
	switch {
	case err == sql.ErrNoRows:
		current = 0
	case err != nil:
		return fmt.Errorf("read db changeset: %w", err)
	}
	logger.Info("database at ChangeId",
		zap.String("kind", kind), zap.Int("dbChangeId", current))

	files, err := fs.ReadDir(fsys, root)
	if err != nil {
		return fmt.Errorf("read migration dir %s: %w", root, err)
	}

	sort.Slice(files, func(i, j int) bool {
		na, _ := strconv.Atoi(strings.Split(files[i].Name(), "_")[0])
		nb, _ := strconv.Atoi(strings.Split(files[j].Name(), "_")[0])
		return na < nb
	})

	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".sql") {
			continue
		}
		fileID, err := strconv.Atoi(strings.Split(f.Name(), "_")[0])
		if err != nil {
			logger.Info("skipping filename not in migration format NNNN_desc.sql",
				zap.String("kind", kind), zap.String("skipFile", f.Name()))
			continue
		}
		if fileID <= current {
			logger.Debug("already migrated",
				zap.String("kind", kind), zap.String("skipFile", f.Name()))
			continue
		}
		logger.Info("should migrate db",
			zap.String("kind", kind),
			zap.Int("schemaChangeId", fileID),
			zap.Int("currentDbChangeId", current),
			zap.String("schemaFile", f.Name()))

		body, err := fs.ReadFile(fsys, path.Join(root, f.Name()))
		if err != nil {
			return fmt.Errorf("read db migration %s: %w", f.Name(), err)
		}

		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
		if err != nil {
			return fmt.Errorf("db migration %s: begin: %w", f.Name(), err)
		}
		// Run the migration SQL and the varvals upsert THROUGH `tx`, not
		// the parent `db`. The earlier shape — db.Exec(body) + tx.Commit
		// of an unused transaction — happened to work because SQLite DDL
		// inside `db.Exec` auto-commits on whatever pool connection it
		// gets, but the `tx.Rollback()` paths on error were dead code:
		// they rolled back an empty transaction while the DDL stayed
		// committed on the other connection. Funnelling both through
		// `tx` makes the rollback meaningful and keeps migration atomic.
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("db migration %s: %w", f.Name(), err)
		}
		// Portable upsert: `ON CONFLICT(var) DO UPDATE` is valid on both
		// SQLite (≥3.24, the bundled version) and Postgres — replaces
		// SQLite-only `INSERT OR REPLACE`. Rebound for `$N` on Postgres.
		// val is a TEXT column. SQLite silently coerces an int bind;
		// pgx is strict and refuses (OID 25). Bind the changeset id as
		// a string so the same statement works on both engines — the
		// read side scans TEXT→int via database/sql's converter.
		if _, err := tx.ExecContext(ctx,
			dialect.Rebind(`INSERT INTO varvals (var, val) VALUES (?, ?)
			 ON CONFLICT(var) DO UPDATE SET val = excluded.val`),
			changesetVar, strconv.Itoa(fileID),
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("db migration %s: update changeset: %w", f.Name(), err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("db migration %s: commit: %w", f.Name(), err)
		}
		logger.Info("migrated db",
			zap.String("kind", kind),
			zap.Int("schemaChangeId", fileID),
			zap.String("schemaFile", f.Name()))
		current = fileID
	}
	return nil
}

// imapStoreMode decides whether to open the IMAP mailbox index on this
// node and whether a failure is fatal: the head needs it (fatal); a shared
// backend is opened everywhere so txco://imap/* on any node project into
// it (warn-and-continue); the bundled sqlite file without the head is not
// opened at all.
func imapStoreMode(personalities, store string) (open, fatal bool) {
	head := strings.Contains(personalities, "imap")
	shared := store != "" && store != "sqlite"
	return head || shared, head
}

// calendarStoreMode is imapStoreMode for the calendar index: the head needs
// it (fatal); a shared backend is opened everywhere so txco://calendar/* on
// any node project into it (warn-and-continue); the bundled sqlite file
// without the head is not opened at all.
func calendarStoreMode(personalities, store string) (open, fatal bool) {
	head := config.Config{Personalities: personalities}.HasPersonality("calendar")
	shared := store != "" && store != "sqlite"
	return head || shared, head
}

// stateStoreMode is calendarStoreMode for the state store: the dispatcher
// needs it (fatal); a shared backend is opened everywhere so txco://state/*
// on any node write into it (warn-and-continue); the bundled sqlite file
// without the dispatcher is not opened at all.
func stateStoreMode(personalities, store string) (open, fatal bool) {
	head := config.Config{Personalities: personalities}.HasPersonality("state")
	shared := store != "" && store != "sqlite"
	return head || shared, head
}

// contactsStoreMode is calendarStoreMode for the contacts index.
func contactsStoreMode(personalities, store string) (open, fatal bool) {
	head := config.Config{Personalities: personalities}.HasPersonality("contacts")
	shared := store != "" && store != "sqlite"
	return head || shared, head
}

// driveStoreMode is calendarStoreMode for the drive index; the head token
// is `webdav`.
func driveStoreMode(personalities, store string) (open, fatal bool) {
	head := config.Config{Personalities: personalities}.HasPersonality("webdav")
	shared := store != "" && store != "sqlite"
	return head || shared, head
}

// gitStoreMode is driveStoreMode for the git index: opened where the `git`
// head runs (fatal there) or wherever the backend is shared.
func gitStoreMode(personalities, store string) (open, fatal bool) {
	head := config.Config{Personalities: personalities}.HasPersonality("git")
	shared := store != "" && store != "sqlite"
	return head || shared, head
}

// driveSinkTransactional decides whether drive mutation events can be
// written inside the drive index transaction: only when the drive index
// and the scheduled store are the SAME shared database. A DSN string
// comparison would be fragile (two spellings of one database); the probe
// is a statement that succeeds only when scheduled_events is reachable on
// the drive index's connection. The bundled sqlite backends are separate
// files by construction, so they never qualify.
func driveSinkTransactional(ctx context.Context, conf config.Config, st *chdrive.Store) bool {
	if conf.DriveStore == "sqlite" || conf.ScheduledStore == "sqlite" || conf.DriveStore != conf.ScheduledStore {
		return false
	}
	rows, err := st.DB().QueryContext(ctx, `SELECT 1 FROM scheduled_events LIMIT 0`)
	if err != nil {
		return false
	}
	_ = rows.Close()
	return true
}

// openScheduledStore decides whether this node opens the scheduled_events
// store, and whether it is the poller's. A node with the scheduled
// personality opens whatever is configured and polls it. A node without it
// opens a SHARED store only, to enqueue (txco://schedule, the drive sink):
// the bundled sqlite file is local, and rows in it would never fire.
func openScheduledStore(personalities, store string) (open, polls bool) {
	if strings.Contains(personalities, "scheduled") {
		return true, true
	}
	return store != "" && store != "sqlite", false
}
