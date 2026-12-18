package module

import (
	"io/fs"
	"log/slog"
	"strings"
	"time"

	"github.com/awesome-goose/goose/types"
	ntxctx "github.com/thescaffold/gox-packages/libs/core/context"
	"github.com/thescaffold/gox-packages/libs/core/events"
	"github.com/thescaffold/gox-packages/libs/core/filter"
	ntxhttp "github.com/thescaffold/gox-packages/libs/core/http"
	"github.com/thescaffold/gox-packages/libs/core/i18n"
	"github.com/thescaffold/gox-packages/libs/core/image"
	"github.com/thescaffold/gox-packages/libs/core/services"
	batchsvc "github.com/thescaffold/gox-packages/libs/core/services/batch"
	"github.com/thescaffold/gox-packages/libs/core/services/kvcache"
	markersvc "github.com/thescaffold/gox-packages/libs/core/services/marker"
	mediasvc "github.com/thescaffold/gox-packages/libs/core/services/media"
	otpsvc "github.com/thescaffold/gox-packages/libs/core/services/otp"
	platformsvc "github.com/thescaffold/gox-packages/libs/core/services/platform"
	syncsvc "github.com/thescaffold/gox-packages/libs/core/services/sync"
	textsvc "github.com/thescaffold/gox-packages/libs/core/services/text"
	throttlersvc "github.com/thescaffold/gox-packages/libs/core/services/throttler"
	uaparsersvc "github.com/thescaffold/gox-packages/libs/core/services/uaparser"
	"github.com/thescaffold/gox-packages/libs/core/ws"
)

// CoreConfig holds runtime configuration for the CoreModule.
type CoreConfig struct {
	// HMACKey signs internal HTTP calls.
	HMACKey string
	// BaseURL is the scaffold gateway used by PlatformService.
	BaseURL string
	// Cache is an optional cache backend; an in-memory backend is used when nil.
	Cache services.CacheBackend
	// CacheKV, when true and Cache is nil, keeps the cache in Goose's kv module on the
	// application's database (services/kvcache), so every process on that database shares it:
	// what one web replica writes (a pending registration, a one-time code, OAuth state, a lock, a
	// rate counter), the next reads. The host imports kv.Root after its sql.Root. Goose shares the
	// first declaration of a type, so kv processed before the root has no database, and every
	// call fails safe with an error that says so. Leave kv's DefaultTTL 0, because a cache write
	// with no ttl never expires. Set CleanupInterval in one process only. TTL is in whole seconds.
	CacheKV bool
	// AuthorizeWS is the JWT validator for incoming WebSocket connections.
	// With none (and no WSHub), the declared hub refuses every connection,
	// unless WSAllowAnonymous.
	AuthorizeWS ws.AuthorizeFn
	// AuthorizeWSJoin decides whether a signed-in client may join a room (the
	// tenant and membership check). With AuthorizeWS, the declared hub is
	// ws.NewWithConfig with both. Without it, any signed-in client may join
	// any room (the original behaviour), and boot logs a warning.
	AuthorizeWSJoin func(c *ws.Client, namespace, room string) error
	// WSAllowAnonymous restores the original open hub when AuthorizeWS is
	// nil: any connection, any room, no principal. Only for a hub that
	// carries nothing private.
	WSAllowAnonymous bool
	// WSHub, when set, is the hub the module declares instead: build it with
	// ws.NewWithConfig for origin checks, per-room and per-message
	// authorization, presence and an Adapter.
	WSHub *ws.WsService
	// ThrottleTTL/ThrottleLimit configure the global throttler service.
	ThrottleTTL   time.Duration
	ThrottleLimit int
	// OtpExpiry sets the OtpService expiry. Zero falls back to 7 minutes.
	OtpExpiry time.Duration
	// MediaBaseURL roots the MediaService (MEDIA_BASE_URL) — translation YAML
	// and other remote text assets are fetched relative to it.
	MediaBaseURL string
	// TranslationPaths are i18n YAML paths pre-loaded into the MediaService at
	// boot, mirroring the TS app bootstrap calling mediaService.load(paths).
	// e.g. "translations/en/ntx/apps/assets.yaml".
	TranslationPaths []string
	// TranslationFS holds translation YAML in the host's binary (go:embed), at the paths
	// translate reads ("translations/en/ntx/apps/identity.yaml"). Every .yaml under
	// translations/ in it is seeded into the MediaService when the module is made, so nothing is
	// fetched (an air-gapped install, no MediaBaseURL); TranslationPaths it does not hold are
	// still fetched.
	TranslationFS fs.FS
}

// CoreModule wires all gox-packages-core services into a single goose module.
// Import it into your app module to gain access to every cross-cutting service.
type CoreModule struct {
	cfg CoreConfig
	// media and lang are constructed once in New so that Declarations, Exports
	// and Boot all share the same singleton instances.
	media *mediasvc.Service
	lang  *i18n.Service
	// kvCache is the CacheKV backend, attached to the container in Configure.
	kvCache *kvcache.Backend
}

// New creates a CoreModule with the given configuration.
func New(cfg CoreConfig) *CoreModule {
	var kvCache *kvcache.Backend
	if cfg.Cache == nil && cfg.CacheKV {
		kvCache = kvcache.New()
		cfg.Cache = kvCache
	}
	if cfg.Cache == nil {
		cfg.Cache = services.NewMemoryBackend()
	}
	media := mediasvc.New(cfg.MediaBaseURL)
	if cfg.TranslationFS != nil {
		seedTranslations(media, cfg.TranslationFS)
	}
	// The translation Service reads YAML through the MediaService cache, exactly
	// like the TS translate() reading via mediaService.get(path).
	lang := i18n.NewService(i18n.MediaLoader{Store: media})
	return &CoreModule{cfg: cfg, media: media, lang: lang, kvCache: kvCache}
}

func (m *CoreModule) Imports() []types.Module { return nil }

// Configure registers the configured (or default in-memory) cache backend as
// a container binding under the services.CacheBackend interface itself.
// Declarations() below also hands the same value out for registry-based
// lookups (Registry.Get/Resolve) within CoreModule's own declarations, but
// that never satisfies a plain inject:"" services.CacheBackend field on a
// DECLARED struct elsewhere in the tree — declaration creation resolves
// inject:"" fields through the container's own bindings map (core/container.go's
// create()), which only ever sees what's explicitly Register-ed here, not
// what's merely Declared. Without this, any module that declares a struct
// with such a field (gox-apps/libs/capital's and notification's AppService
// both do) fails to hydrate with CANNOT_CREATE_INTERFACE_FIELD the moment
// its declaration is created, regardless of whether it imports CoreModule
// directly or transitively.
func (m *CoreModule) Configure(container types.Container) error {
	if m.kvCache != nil {
		m.kvCache.Attach(container)
	}
	return container.Register(
		func() services.CacheBackend {
			return m.cfg.Cache
		},
		"",
		true,
	)
}

func (m *CoreModule) Declarations() []any {
	// One bus per process, shared by every module (events.Default).
	bus := events.Default()
	tracker := events.NewTrackerService(bus)
	httpClient := ntxhttp.New(m.cfg.HMACKey)
	syncService := syncsvc.New(m.cfg.Cache)

	return []any{
		bus,
		tracker,
		httpClient,
		m.wsHub(),
		&ntxctx.Middleware{},
		filter.NewErrorMiddleware(tracker),
		&image.Service{},
		m.cfg.Cache,
		syncService,
		batchsvc.New(syncService),
		markersvc.New(m.cfg.Cache),
		m.media,
		m.lang,
		otpsvc.New(m.cfg.Cache, m.cfg.OtpExpiry),
		platformsvc.New(httpClient, m.cfg.BaseURL),
		textsvc.New(),
		throttlersvc.New(m.cfg.Cache, m.cfg.ThrottleTTL, m.cfg.ThrottleLimit),
		uaparsersvc.New(),
	}
}

func (m *CoreModule) Exports() []any {
	return m.Declarations()
}

// Boot pre-loads the configured translation YAML paths into the MediaService,
// mirroring the TS application bootstrap which calls mediaService.load(paths)
// so that translate() can resolve keys from the in-memory cache. Fetch failures
// are swallowed by MediaService.Load (a missing file degrades to the tail key
// at translate time), so Boot never fails the kernel.
func (m *CoreModule) Boot(_ types.Kernel) error {
	if len(m.cfg.TranslationPaths) > 0 {
		_ = m.media.Load(m.cfg.TranslationPaths)
	}
	return nil
}

// wsHub is the hub the module declares (W1: secure by default): WSHub;
// else, with an authenticator and a room check, ws.NewWithConfig; with an
// authenticator alone, the original any-room hub (warned); with neither, a
// hub that refuses every connection, unless WSAllowAnonymous asks for the
// original open one.
func (m *CoreModule) wsHub() *ws.WsService {
	switch {
	case m.cfg.WSHub != nil:
		return m.cfg.WSHub
	case m.cfg.AuthorizeWS == nil && m.cfg.WSAllowAnonymous:
		return ws.New(nil)
	case m.cfg.AuthorizeWS == nil:
		return ws.Closed()
	case m.cfg.AuthorizeWSJoin == nil:
		slog.Default().Warn("core: the WebSocket hub lets any signed-in client join any room; set CoreConfig.AuthorizeWSJoin")
		return ws.New(m.cfg.AuthorizeWS)
	}
	h, err := ws.NewWithConfig(ws.Config{Authorize: m.cfg.AuthorizeWS, AuthorizeJoin: m.cfg.AuthorizeWSJoin})
	if err != nil {
		slog.Default().Error("core: the WebSocket hub could not be built, so it refuses every connection", "error", err)
		return ws.Closed()
	}
	return h
}

// seedTranslations caches every .yaml under translations/ in fsys, by its path.
func seedTranslations(media *mediasvc.Service, fsys fs.FS) {
	_ = fs.WalkDir(fsys, "translations", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".yaml") {
			return nil
		}
		if b, err := fs.ReadFile(fsys, p); err == nil {
			media.Seed(p, string(b))
		}
		return nil
	})
}
