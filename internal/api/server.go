// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package api serves the HTTP and WebSocket API
package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/discovery"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/getmatinee/matinee-server/internal/product"
	"github.com/getmatinee/matinee-server/internal/remotemedia"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/getmatinee/matinee-server/internal/workgroup"
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

type Server struct {
	router              *gin.Engine
	db                  *sql.DB
	config              *config.Config
	jobs                *scanner.Scanner
	discovery           *discovery.Announcer
	listenPort          atomic.Int32
	vanishedFiles       sync.Map
	fileOpens           singleflight.Group
	lookupPause         lookupPause
	metadataSettings    settingCache[models.MetadataSettings]
	transcodingSettings settingCache[models.TranscodingSettings]
	scannerSettings     settingCache[models.ScannerSettings]
	jobsSettings        settingCache[models.JobsSettings]
	serverSettings      settingCache[models.ServerSettings]
	emailSettings       settingCache[models.EmailSettings]
	pluginsSettings     settingCache[models.PluginsSettings]
	transcoder          *transcode.Manager
	jobHub              *wsHub
	scheduleDirty       chan struct{}
	startedAt           time.Time
	bandwidth           bandwidthRecorder
	streamModes         streamModes
	playEvents          playEventBuffer
	playback            playbackGate
	plugins             *plugins.Manager
	debug               atomic.Bool
	streamAdmissions    streamAdmissions
	attempts            playbackAttempts
	streamAuthMu        sync.Mutex
	streamAuth          map[string]streamAuthEntry
	assetViewersMu      sync.Mutex
	assetViewers        map[string]assetViewerEntry
	assetViewersSwept   time.Time
	artworkAccess       artworkAccess
	deviceSeenMu        sync.Mutex
	deviceSeen          map[string]time.Time
	mailKick            chan struct{}
	stoppedPlaybackMu   sync.Mutex
	stoppedPlayback     map[string]playbackStop
	background          context.Context
	backgroundCancel    context.CancelFunc
	backgroundWork      workgroup.Gate
	introSlots          chan struct{}
	introSlotsOnce      sync.Once
	problems            problemRegistry
	health              healthState
	castOnDemand        sync.Map
	jobLogMu            sync.Mutex
	jobLogSent          map[uuid.UUID]int
	trickplayCapMu      sync.Mutex
	trickplayIndexMu    sync.Mutex
	trickplayIndexOnce  sync.Once
	lyricsSyncMu        sync.Mutex
	lyricsSyncPending   map[uuid.UUID]struct{}
	lyricsSyncRunning   bool
	devicePairings      devicePairingStore
	searchCandidates    searchCandidates
}

// Servers without background workers still need a non-nil query context
func (s *Server) bgCtx() context.Context {
	if s.background == nil {
		return context.Background()
	}
	return s.background
}

func (s *Server) startBackground(run func()) bool {
	if s.bgCtx().Err() != nil || !s.backgroundWork.Enter() {
		return false
	}
	go func() {
		defer s.backgroundWork.Leave()
		s.runGuarded(run)
	}()
	return true
}

// Background work shares the process with every stream, so its panic becomes an admin alert instead of a crash
func (s *Server) runGuarded(run func()) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("background task panicked: %v\n%s", rec, debug.Stack())
			s.alertCoded("error", "A background job crashed. See Server logs.", "alerts.backgroundJobCrashed", nil)
		}
	}()
	run()
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type rowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func NewServer(cfg *config.Config, db *sql.DB) *Server {
	// The stored debug setting decides the mode once it is loaded, and gin.New already warns in debug mode
	gin.SetMode(gin.ReleaseMode)

	gin.DefaultErrorWriter = io.MultiWriter(os.Stderr, logbuffer.NewTeeWriter())
	router := gin.New()
	// Until gin is told whom to trust it believes a forwarded client address from any peer, and the rate limiters key on that address
	if err := router.SetTrustedProxies(cfg.TrustedProxies); err != nil {
		log.Printf("WARNING: TRUSTED_PROXIES was rejected, so every client is taken by its socket address: %v", err)
		_ = router.SetTrustedProxies(nil)
	}
	router.Use(gin.Recovery())
	corsConfig := cors.DefaultConfig()

	if len(cfg.CORSOrigins) == 0 {
		corsConfig.AllowOriginFunc = func(origin string) bool { return true }
		corsConfig.AllowCredentials = false
	} else {
		corsConfig.AllowOrigins = append(slices.Clone(cfg.CORSOrigins), "https://localhost", "http://localhost")
		corsConfig.AllowOriginFunc = func(origin string) bool {
			return origin == "capacitor://localhost"
		}
		corsConfig.AllowCredentials = true
	}
	corsConfig.AllowMethods = []string{"GET", "POST", "PUT", "DELETE", "OPTIONS", "PATCH", "HEAD"}
	corsConfig.AllowHeaders = []string{
		"Origin",
		"Content-Type",
		"Accept",
		"Authorization",
		"X-Requested-With",
		"Cache-Control",
		"X-CSRF-Token",
		"X-Matinee-Device",
	}
	corsConfig.ExposeHeaders = []string{
		"Content-Length",
		"Content-Type",
		"Cache-Control",
		"Retry-After",
		"X-Total-Count",
	}
	corsConfig.MaxAge = 12 * time.Hour
	router.Use(cors.New(corsConfig))

	server := &Server{
		searchCandidates: searchCandidates{ttl: searchCandidateTTL},
		router:           router,
		db:               db,
		config:           cfg,
		discovery:        discovery.NewAnnouncer(log.Printf),
		startedAt:        time.Now(),
		streamAuth:       map[string]streamAuthEntry{},
	}
	server.background, server.backgroundCancel = context.WithCancel(context.Background())
	router.Use(server.ginRequestLogger())
	metadata.TuneHTTPTransport()

	// The first pass creates the data directories, so it runs before the transcoder starts using them
	server.checkDataDirs(server.bgCtx())

	server.transcoder = transcode.NewManager(transcode.ManagerConfig{
		FFmpegPath:         transcode.FFmpegBin,
		FFprobePath:        transcode.FFprobeBin,
		CacheDir:           cfg.HLSCachePath,
		SessionIdleTimeout: time.Duration(cfg.SessionIdleTimeoutMin) * time.Minute,
		MaxConcurrentJobs:  cfg.TranscodeMaxJobs,
		FFmpegThreads:      cfg.TranscodeFFmpegThreads,
		MaxLiveWriters:     cfg.TranscodeMaxLiveWriters,
		EnableRemux:        cfg.TranscodeLiveRemux,
		AheadHigh:          cfg.TranscodeAheadHigh,
		AheadLow:           cfg.TranscodeAheadLow,
		SeekThreshold:      cfg.TranscodeSeekThreshold,
		HWProbe:            cfg.TranscodeHWProbe,
		Debug:              server.debug.Load,
	})
	log.Printf("Transcoder ready: %s", server.transcoder.Capabilities().Summary())
	transcode.ConfigureDownloads(transcode.DownloadsConfig{
		MaxConcurrent:      cfg.DownloadMaxConcurrent,
		AudioMaxConcurrent: cfg.DownloadAudioMaxConcurrent,
	})
	server.initRuntimeServerSettings()
	server.jobHub = newWSHub(jobWSSendBuffer)
	server.scheduleDirty = make(chan struct{}, 1)
	server.startScheduleBroadcaster()
	remotemedia.Configure(filepath.Join(cfg.MetadataCachePath, "remote"))
	server.jobs = scanner.New(server.scannerDeps())
	server.plugins = plugins.NewManager(plugins.Deps{
		DB:              db,
		Dir:             cfg.PluginsPath,
		Secret:          cfg.JWTSecret,
		Debug:           server.debug.Load,
		ActivityChanged: server.notifySchedules,
		WatchChanged:    server.playback.forget,
		Libraries:       server.jobs,
		RemoveLibrary:   server.removeLibrary,
		MediaFolder:     server.pluginMediaFolder,
	})
	server.plugins.LoadInstalled()
	server.startPeriodicWorker(playEventFlushInterval, playEventFlushInterval, func() {
		_ = server.flushPlayEvents(server.bgCtx())
	})
	server.startBandwidthPersistence()
	for _, job := range scheduledJobs() {
		server.startPeriodicJob(job)
	}
	server.startProblemChecks()
	server.startInsightsBroadcaster()
	server.startMailWorker()
	server.setupRoutes()
	server.jobs.Start()
	server.loadTranscodingSettings()
	server.startBackground(func() {
		transcode.PruneDownloadCache(server.downloadBaseDir(), server.downloadCacheMaxBytes())
		transcode.PruneThumbCache(server.config.MetadataCachePath, transcode.ThumbCacheMaxBytes)
		server.ensureTrickplayIndex()
		if _, err := server.unwritableLibraryRoots(server.bgCtx()); err != nil {
			server.logDebug("media write probe: %v", err)
		}
	})
	return server
}

// The plugin manager is made after the scanner, so it is only reached through functions here
func (s *Server) scannerDeps() scanner.Deps {
	return scanner.Deps{
		DB:                         s.db,
		Config:                     s.config,
		Emit:                       func(event string, payload map[string]any) { s.plugins.Emit(event, payload) },
		DebugEnabled:               s.debug.Load,
		LogDebug:                   s.logDebug,
		LoadLibrary:                s.loadLibrary,
		RelativeFromMediaRoot:      func(path string) string { return mediapath.Relative(s.config.MediaPath, path) },
		AssetURLFromPath:           s.assetURLFromPath,
		MetadataSettingsForLibrary: s.metadataSettingsForLibrary,
		NewMetadataApplyContext:    s.newMetadataApplyContext,
		CurrentScannerSettings:     s.currentScannerSettings,
		WriteEpisodeNFOFromDB:      func(episodeID uuid.UUID) { s.writeEpisodeNFOFromDB(episodeID, metadata.FillNFO) },
		EnrichMatchedMedia:         s.enrichMatchedMedia,
		NotifySchedules:            s.notifySchedules,
		BroadcastJobByID:           s.broadcastJobByID,
		AlertCoded:                 s.alertCoded,
		JobActivatedAt:             s.jobActivatedAt,
		MarkJobActivated:           s.markJobActivated,
		WatchChanged:               s.libraryWatchChanged,
		MergeBookSeries:            mergeBookSeries,
		RewriteBookSeriesNFOs:      s.rewriteBookSeriesNFOs,
		LibraryChanged:             s.libraryChanged,
		SyncPluginLibrary: func(ctx context.Context, pluginID, key string, report func(progress int, item string), logf func(line string)) (plugins.LibraryChanges, error) {
			return s.plugins.SyncLibrary(ctx, pluginID, key, report, logf)
		},
	}
}

func (s *Server) setupRoutes() {
	s.router.Use(capRequestBody)
	s.router.NoRoute(func(c *gin.Context) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Not found"})
	})

	api := s.router.Group("/api")

	api.GET("/assets", s.serveAsset)
	api.GET("/files/download", s.downloadFile)
	api.GET("/public/config", s.getPublicConfig)
	api.GET("/branding/logo", s.serveBrandLogo)
	api.GET("/branding/icon", s.serveBrandIcon)
	api.GET("/avatars/:file", s.serveAvatar)
	api.GET("/jobs", s.requireAdmin, s.blockInKidsMode, s.listAllJobs)
	api.GET("/ws/jobs", s.wsJobs)
	api.GET("/ws/logs", s.wsLogs)
	api.GET("/ws/plugins/:pluginId/logs", s.wsPluginLogs)
	api.GET("/ws/alerts", s.wsAlerts)
	api.GET("/ws/insights", s.wsInsights)

	api.POST("/stream/sessions", s.requireAuth, s.createStreamSession)
	api.DELETE("/stream/sessions/:sessionId", s.requireAuth, s.deleteStreamSession)
	api.GET("/stream/play", s.trackBandwidth, s.playStream)
	api.GET("/stream/subtitle", s.serveDirectSubtitle)
	api.GET("/stream/:sessionId/*resource", s.trackBandwidth, s.serveStreamResource)
	api.GET("/trickplay/:fileId/:resource", s.trackBandwidth, s.followReplaced("fileId"), s.serveTrickplay)
	api.GET("/extras/:id/still", s.serveExtraStill)

	settings := api.Group("/settings", s.requireAdmin, s.blockInKidsMode)
	{
		settings.GET("/metadata", s.getMetadataSettingsHandler)
		settings.PUT("/metadata", s.updateMetadataSettingsHandler)
		settings.POST("/metadata/test/:provider", s.testMetadataProvider)
		settings.GET("/transcoding", s.getTranscodingSettingsHandler)
		settings.GET("/transcoding/capabilities", s.getTranscodeCapabilities)
		settings.PUT("/transcoding", s.updateTranscodingSettingsHandler)
		settings.GET("/transcoding/caches", s.getCacheUsageHandler)
		settings.GET("/server", s.getServerSettingsHandler)
		settings.PUT("/server", s.updateServerSettingsHandler)
		settings.GET("/scanner", s.getScannerSettingsHandler)
		settings.PUT("/scanner", s.updateScannerSettingsHandler)
		settings.GET("/jobs", s.getJobsSettingsHandler)
		settings.PUT("/jobs", s.updateJobsSettingsHandler)
		settings.POST("/branding/logo", s.uploadBrandLogo)
		settings.DELETE("/branding/logo", s.deleteBrandLogo)
		settings.GET("/registration-secrets", s.getRegistrationSecretsHandler)
		settings.POST("/registration-secrets", s.postRegistrationSecretsHandler)
		settings.GET("/email", s.getEmailSettingsHandler)
		settings.PUT("/email", s.updateEmailSettingsHandler)
		settings.POST("/email/test", s.testEmailSettingsHandler)
		settings.GET("/email/queue", s.listMailQueue)
		settings.POST("/email/queue/:id/retry", s.retryMailQueueEntry)
		settings.DELETE("/email/queue/:id", s.deleteMailQueueEntry)
	}

	admin := api.Group("/admin", s.requireAdmin, s.blockInKidsMode)
	{
		admin.GET("/users", s.listAdminUsers)
		admin.POST("/users", s.createAdminUser)
		admin.PUT("/users/:id", s.updateAdminUser)
		admin.PUT("/users/:id/password", s.resetAdminUserPassword)
		admin.POST("/users/:id/detach", s.detachAdminUserDirectory)
		admin.POST("/users/:id/link", s.linkAdminUserDirectory)
		admin.DELETE("/users/:id/totp", s.clearAdminUserTOTP)
		admin.DELETE("/users/:id/avatar", s.deleteAdminUserAvatar)
		admin.GET("/users/:id/sign-ins", s.listAdminUserSignIns)
		admin.DELETE("/users/:id", s.deleteAdminUser)
		admin.GET("/users/:id/libraries", s.getAdminUserLibraries)
		admin.PUT("/users/:id/libraries", s.updateAdminUserLibraries)
		admin.GET("/server/statistics", s.getServerStatistics)
		admin.GET("/activity/user-stats", s.getUserActivityStats)
		admin.GET("/activity/user-stats/:userId/history", s.getUserActivityHistory)
		admin.POST("/activity/stop", s.stopPlaybackHandler)
		admin.GET("/cast/status", s.getCastStatus)
		admin.GET("/jobs/schedules", s.listJobSchedules)
		admin.POST("/jobs/schedules/:id/run", s.runJobScheduleNow)
		admin.GET("/files", s.browseFiles)
		admin.GET("/files/locate", s.locateFile)
		admin.GET("/files/preview", s.previewFile)
		admin.POST("/files/download-link", s.issueFileDownloadLink)
		admin.GET("/files/stat", s.statFile)
		admin.PATCH("/files", s.renameFile)
		admin.DELETE("/files", s.deleteFile)
		admin.GET("/plugins", s.listInstalledPlugins)
		admin.GET("/plugins/extensions", getPluginExtensions)
		admin.POST("/plugins/install", s.installPlugin)
		admin.GET("/plugins/catalog", s.getPluginCatalog)
		admin.PATCH("/plugins/catalog", s.updatePluginCatalog)
		admin.GET("/plugins/registries", s.listPluginRegistries)
		admin.POST("/plugins/registries", s.addPluginRegistry)
		admin.DELETE("/plugins/registries/:id", s.deletePluginRegistry)
		admin.POST("/plugins/:pluginId/enable", s.setPluginEnabled(true))
		admin.POST("/plugins/:pluginId/disable", s.setPluginEnabled(false))
		admin.DELETE("/plugins/:pluginId", s.removePlugin)
		admin.PUT("/plugins/:pluginId/config", s.updatePluginConfig)
		admin.GET("/media/:id/metadata", s.getAdminMediaMetadata)
		admin.PATCH("/media/:id/metadata", s.updateAdminMediaMetadata)
		admin.PATCH("/book-series", s.updateBookSeries)
		admin.GET("/media/:id/search", s.searchAdminMediaMetadata)
		admin.POST("/media/:id/identify", s.identifyAdminMedia)
		admin.GET("/media/:id/images", s.getAdminMediaImages)
		admin.POST("/media/:id/images", s.applyAdminMediaImage)
		admin.DELETE("/media/:id/images", s.removeAdminMediaImage)
		admin.GET("/media/:id/episodes/:episodeId/metadata", s.getAdminEpisodeMetadata)
		admin.PATCH("/media/:id/episodes/:episodeId/metadata", s.updateAdminEpisodeMetadata)
		admin.POST("/media/:id/episodes/:episodeId/identify", s.identifyAdminEpisode)
		admin.GET("/media/:id/episodes/:episodeId/images", s.getAdminEpisodeImages)
		admin.POST("/media/:id/episodes/:episodeId/images", s.applyAdminEpisodeImage)
		admin.GET("/media/files/:fileId/probe", s.followReplaced("fileId"), s.getAdminMediaFileProbe)
		admin.POST("/media/files/:fileId/lyrics", s.followReplaced("fileId"), s.refetchTrackLyrics)
		admin.POST("/media/:id/reclassify", s.reclassifyAdminMedia)
		admin.GET("/media/:id/intro-status", s.getAdminIntroStatus)
		admin.POST("/media/:id/seasons/:seasonNumber/detect-intros", s.detectSeasonIntrosHandler)
		admin.GET("/metadata/review", s.listMetadataReview)
		admin.POST("/metadata/review/:id/retry", s.retryMetadataReviewItem)
		admin.POST("/metadata/review/retry-all", s.retryAllMetadataReview)
	}

	api.Any("/plugins/:pluginId/hook/:name", s.requireAdmin, s.blockInKidsMode, s.pluginHook)
	api.GET("/plugins/:pluginId/callback", s.pluginCallback)

	api.POST("/client-logs", s.requireAuth, s.postClientLog)

	api.GET("/health", s.healthCheck)
	api.GET("/version", s.apiVersion)

	auth := api.Group("/auth")
	{
		auth.GET("/status", s.authStatus)
		auth.POST("/register", s.register)
		auth.POST("/login", s.login)
		auth.POST("/device/start", s.startDevicePairing)
		auth.POST("/device/token", s.redeemDevicePairing)
		auth.POST("/refresh", s.refreshSession)
		auth.POST("/logout", s.logout)
		auth.POST("/registration/validate-secret", s.registrationValidateSecret)
		auth.POST("/registration/start", s.registrationStart)
		auth.POST("/registration/verify-pin", s.registrationVerifyPin)
		auth.GET("/registration/verify", s.registrationVerifyLink)
		auth.POST("/registration/complete", s.registrationComplete)
		auth.POST("/password-reset", s.requestPasswordReset)
		auth.POST("/password-reset/complete", s.completePasswordReset)
		auth.POST("/sso/exchange", s.exchangeSSOTicket)
	}

	media := api.Group("/media", s.requireAuth)
	{
		media.GET("", s.listMedia)
		media.GET("/:id", s.getMedia)
		media.GET("/:id/extended", s.getMediaExtended)
		media.GET("/:id/cast", s.getMediaCast)
		media.GET("/:id/related", s.getRelatedMedia)
		media.GET("/:id/extras", s.getMediaExtras)
	}

	tv := api.Group("/tv", s.requireAuth)
	{
		tv.GET("", s.listTVSeries)
		tv.GET("/:id", s.getTVSeries)
		tv.GET("/:id/seasons", s.getTVSeasons)
		tv.GET("/:id/seasons/:seasonNumber/episodes", s.getTVEpisodes)
	}

	music := api.Group("/music", s.requireAuth)
	{
		music.GET("", s.listMusic)
		music.GET("/tracks", s.listMusicTracks)
		music.GET("/artists", s.listMusicArtists)
		music.GET("/artist", s.getMusicArtist)
		music.GET("/recent", s.getRecentMusic)
		music.GET("/favorites", s.listFavoriteTracks)
		music.GET("/favorites/ids", s.listFavoriteTrackIDs)
		music.PUT("/favorites/:media_file_id", s.addFavoriteTrack)
		music.DELETE("/favorites/:media_file_id", s.removeFavoriteTrack)
		music.GET("/lyrics/:media_file_id", s.getTrackLyrics)
	}

	audiobooks := api.Group("/audiobooks", s.requireAuth)
	{
		audiobooks.GET("", s.listAudiobooks)
		audiobooks.GET("/series-meta", s.getBookSeriesMeta)
	}

	// The browse catalog for Android Auto and CarPlay, music and audiobooks only
	car := api.Group("/car", s.requireAuth)
	{
		car.GET("/browse", s.carBrowse)
		car.GET("/resolve", s.carResolve)
	}

	api.GET("/search", s.requireAuth, s.globalSearch)
	api.GET("/people/:id", s.requireAuth, s.getPerson)

	lists := api.Group("/lists", s.requireAuth)
	{
		lists.GET("", s.listUserLists)
		lists.POST("", s.createUserList)
		lists.GET("/:id", s.getUserList)
		lists.PUT("/:id", s.updateUserList)
		lists.DELETE("/:id", s.deleteUserList)
		lists.POST("/:id/items", s.addUserListItem)
		lists.DELETE("/:id/items/:mediaId", s.removeUserListItem)
		lists.PUT("/:id/order", s.reorderUserList)
		lists.GET("/:id/shares", s.getCollectionShares(userListShareScope))
		lists.PUT("/:id/shares", s.updateCollectionShares(userListShareScope))
	}

	playlists := api.Group("/playlists", s.requireAuth)
	{
		playlists.GET("", s.listPlaylists)
		playlists.GET("/track-ids", s.listPlaylistTrackIDs)
		playlists.POST("", s.createPlaylist)
		playlists.GET("/:id", s.getPlaylist)
		playlists.PUT("/:id", s.updatePlaylist)
		playlists.DELETE("/:id", s.deletePlaylist)
		playlists.POST("/:id/tracks", s.addPlaylistTrack)
		playlists.DELETE("/:id/tracks/:trackId", s.removePlaylistTrack)
		playlists.DELETE("/:id/ghost-tracks/:ghostId", s.removePlaylistGhostTrack)
		playlists.PUT("/:id/order", s.reorderPlaylist)
		playlists.GET("/:id/shares", s.getCollectionShares(playlistShareScope))
		playlists.PUT("/:id/shares", s.updateCollectionShares(playlistShareScope))
	}

	genres := api.Group("/genres", s.requireAuth)
	{
		genres.GET("", s.listGenres)
	}

	libraries := api.Group("/libraries")
	{
		libraries.GET("", s.requireAuth, s.listLibraries)
		libraries.GET("/:id", s.requireAuth, s.getLibrary)
		libraries.POST("", s.requireAdmin, s.blockInKidsMode, s.createLibrary)
		libraries.PUT("/order", s.requireAdmin, s.blockInKidsMode, s.reorderLibraries)
		libraries.PATCH("/:id", s.requireAdmin, s.blockInKidsMode, s.updateLibrary)
		libraries.DELETE("/:id", s.requireAdmin, s.blockInKidsMode, s.deleteLibrary)
		libraries.GET("/:id/stats", s.requireAdmin, s.blockInKidsMode, s.getLibraryStats)
		libraries.GET("/:id/file-problems", s.requireAdmin, s.blockInKidsMode, s.listFileProblems)
		libraries.POST("/:id/scan", s.requireAdmin, s.blockInKidsMode, s.enqueueLibraryScan)
		libraries.POST("/:id/refresh-metadata", s.requireAdmin, s.blockInKidsMode, s.refreshLibraryMetadata)
		libraries.GET("/:id/jobs/:jobId", s.requireAdmin, s.blockInKidsMode, s.getLibraryJob)
		libraries.DELETE("/:id/jobs/:jobId", s.requireAdmin, s.blockInKidsMode, s.cancelLibraryJob)
		libraries.GET("/:id/recent", s.requireAuth, s.getLibraryRecentMedia)
	}

	playback := api.Group("/playback", s.requireAuth, s.followReplaced("media_file_id"))
	{
		playback.GET("/state/:media_file_id", s.getPlaybackState)
		playback.PUT("/state", s.updatePlaybackState)
		playback.POST("/state/batch", s.updatePlaybackStateBatch)
		playback.POST("/watched", s.setPlaybackWatched)
		playback.GET("/recent", s.getRecentPlayback)
		playback.DELETE("/recent/:media_id", s.hideFromContinue)
		playback.GET("/subtitle-offset/:media_file_id", s.getSubtitleOffset)
		playback.PUT("/subtitle-offset/:media_file_id", s.putSubtitleOffset)
		playback.POST("/summary", s.postPlaybackSummary)
		playback.GET("/rules", s.getPlaybackRules)
		playback.GET("/media/:id", s.getMediaPlaybackState)
		playback.GET("/series/:id/resume", s.getSeriesResume)
		playback.PUT("/series/:id/tracks", s.putSeriesTrackPrefs)
	}

	api.GET("/media-files/:id/tracks", s.requireAuth, s.followReplaced("id"), s.getMediaFileTracks)
	api.GET("/media/languages", s.requireAuth, s.listMediaLanguages)
	api.GET("/media/letters", s.requireAuth, s.listMediaLetters)
	api.GET("/me/library-languages", s.requireAuth, s.listLibraryLanguagePrefs)
	api.PUT("/me/library-languages/:id", s.requireAuth, s.putLibraryLanguagePrefs)
	api.GET("/media-files/:id/download", s.requireAuth, s.followReplaced("id"), s.downloadMediaFile)

	downloads := api.Group("/downloads", s.requireAuth, s.followReplaced("media_file_id"))
	{
		downloads.POST("/prepare", s.prepareDownload)
		downloads.POST("/estimate", s.estimateDownload)
		downloads.POST("/cancel", s.cancelDownloadRender)
		downloads.GET("/status/:media_file_id", s.downloadStatus)
		downloads.GET("/subtitles/:media_file_id/:index", s.downloadSubtitle)
	}

	me := api.Group("/me", s.requireAuth)
	{
		me.GET("/preferences", s.getUserPreferences)
		me.PUT("/preferences", s.blockInKidsMode, s.updateUserPreferences)
		me.GET("/account", s.getMeAccount)
		me.GET("/asset-token", s.issueAssetToken)
		me.PUT("/account", s.blockInKidsMode, s.updateMeAccount)
		me.PUT("/password", s.blockInKidsMode, s.updateMePassword)
		me.DELETE("/account", s.blockInKidsMode, s.deleteMeAccount)
		me.POST("/avatar", s.blockInKidsMode, s.uploadMeAvatar)
		me.DELETE("/avatar", s.blockInKidsMode, s.deleteMeAvatar)
		me.POST("/totp/setup", s.blockInKidsMode, s.setupMeTOTP)
		me.POST("/totp/verify", s.blockInKidsMode, s.verifyMeTOTP)
		me.POST("/totp/disable", s.blockInKidsMode, s.disableMeTOTP)
		me.GET("/sign-ins", s.listMySignIns)
		me.GET("/devices", s.listMyDevices)
		me.POST("/device-pairing/:code", s.blockInKidsMode, s.approveDevicePairing)
		me.PUT("/device", s.putMyDevice)
		me.POST("/devices", s.blockInKidsMode, s.createMyDevice)
		me.DELETE("/devices/:id", s.blockInKidsMode, s.deleteMyDevice)
		me.GET("/kids", s.blockInKidsMode, s.getMeKids)
		me.PUT("/kids", s.blockInKidsMode, s.updateMeKids)
		me.POST("/kids/activate", s.activateKidsMode)
		me.POST("/kids/deactivate", s.deactivateKidsMode)
		me.PUT("/profile-pin", s.blockInKidsMode, s.putProfilePIN)
		me.DELETE("/profile-pin", s.blockInKidsMode, s.deleteProfilePIN)
		me.POST("/profile/unlock", s.unlockProfile)
	}

	api.GET("/playback/next/:media_file_id", s.requireAuth, s.followReplaced("media_file_id"), s.getNextPlayable)
	api.GET("/playback/prev/:media_file_id", s.requireAuth, s.followReplaced("media_file_id"), s.getPrevPlayable)
	api.GET("/playback/markers/:media_file_id", s.requireAuth, s.followReplaced("media_file_id"), s.getPlaybackMarkers)

}

// Listeners on loopback cannot be reached from the home network, so only one on every interface or on a network address announces
func (s *Server) announceOn(addr net.Addr) {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || tcp.IP.IsLoopback() {
		return
	}
	s.listenPort.Store(int32(tcp.Port))
	s.applyDiscovery()
}

// Serves until ctx is canceled, then drains connections and writes out the in-memory buffers
func (s *Server) Start(ctx context.Context, addr string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		IdleTimeout:       120 * time.Second,
	}
	errs := make(chan error, 1)
	// Binding first means a port that is taken never gets announced on the home network
	listener, listenErr := net.Listen("tcp", addr)
	if listenErr != nil {
		errs <- listenErr
	} else {
		go func() { errs <- srv.Serve(listener) }()
		s.announceOn(listener.Addr())
	}
	var serveErr error
	select {
	case serveErr = <-errs:
	case <-ctx.Done():
	}
	// The goodbye goes out first, so the apps stop offering a server that is about to close
	discoveryCtx, cancelDiscovery := context.WithTimeout(context.Background(), 2*time.Second)
	s.discovery.Stop(discoveryCtx)
	cancelDiscovery()
	httpCtx, cancelHTTP := context.WithTimeout(context.Background(), 5*time.Second)
	if err := srv.Shutdown(httpCtx); err != nil {
		_ = srv.Close()
	}
	cancelHTTP()
	s.backgroundCancel()
	if err := s.flushPlayEvents(context.Background()); err != nil {
		serveErr = errors.Join(serveErr, fmt.Errorf("play history shutdown flush: %w", err))
	}
	if err := s.flushBandwidth(context.Background()); err != nil {
		serveErr = errors.Join(serveErr, fmt.Errorf("bandwidth shutdown flush: %w", err))
	}
	if !s.jobs.Stop() {
		serveErr = errors.Join(serveErr, errors.New("scanner workers did not stop within their shutdown budget"))
	}
	backgroundCtx, cancelBackground := context.WithTimeout(context.Background(), 5*time.Second)
	if !s.backgroundWork.CloseAndWait(backgroundCtx) {
		serveErr = errors.Join(serveErr, errors.New("background jobs did not stop within five seconds"))
	}
	cancelBackground()
	pluginCtx, cancelPlugins := context.WithTimeout(context.Background(), 5*time.Second)
	if err := s.plugins.Shutdown(pluginCtx); err != nil {
		serveErr = errors.Join(serveErr, fmt.Errorf("plugin shutdown: %w", err))
	}
	cancelPlugins()
	transcodeCtx, cancelTranscoder := context.WithTimeout(context.Background(), 5*time.Second)
	s.transcoder.Shutdown(transcodeCtx)
	cancelTranscoder()
	return serveErr
}

var ginStdoutLogger = log.New(os.Stdout, "", log.LstdFlags)

// Logs each HTTP request without gin's embedded timestamp
func (s *Server) ginRequestLogger() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		status := c.Writer.Status()
		level := "debug"
		switch {
		case status >= 500:
			level = "error"
		case status >= 400:
			level = "warn"
		}
		if level == "debug" && !s.debug.Load() {
			return
		}
		msg := fmt.Sprintf("[GIN] %3d | %13v | %15s | %-7s %s",
			status, time.Since(start), c.ClientIP(), c.Request.Method, c.Request.URL.Path)
		logbuffer.Append(level, "backend", msg)
		ginStdoutLogger.Println(msg)
	}
}

func (s *Server) logDebug(format string, args ...any) {
	if !s.debug.Load() {
		return
	}
	log.Printf("[DEBUG] "+format, args...)
}

func (s *Server) alertCoded(level, message, code string, params map[string]string) {
	logbuffer.AlertCoded(level, "backend", message, code, params)
}

// Answers ok only when the database responds
func (s *Server) healthCheck(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	var one int
	if err := s.db.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		c.JSON(503, gin.H{"status": "degraded"})
		return
	}
	c.JSON(200, gin.H{"status": "ok"})
}

const APILevel = 3

// Oldest client API level this server still serves, so a client accepts any server whose range covers its own level
const MinAPILevel = 3

func (s *Server) apiVersion(c *gin.Context) {
	c.JSON(200, gin.H{
		"product":         product.Name,
		"app_version":     product.Version,
		"api_version":     APILevel,
		"min_api_version": MinAPILevel,
		"website_url":     product.WebsiteURL,
		"repository_url":  product.RepositoryURL,
	})
}
