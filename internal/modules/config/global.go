package config

import "fmt"

var ReadOnly *GlobalReadOnly = nil

const (
	defaultCloudConvertCheckIntervalSecs                 = 180
	defaultCloudConvertMaxConcurrentDownloads            = 1
	defaultFFmpegCheckIntervalSecs                       = 60
	defaultFFmpegMaxConcurrentTasks                      = 1
	defaultFFmpegAllowDuringRecordingMaxActiveRecordings = 1
	defaultLiveStreamWriterSyncPeriodSecs                = 0 // Disable periodic sync to reduce SD card wear; data syncs only on Close()
	defaultLiveStreamWriterColdCacheReleaseSecs          = 60
	defaultLiveStreamWriterFlushPeriodSecs               = 15
	defaultLiveStreamWriterChanBufferSize                = 64
	defaultLiveStreamWriterBytesPoolSize                 = 512 * 1024 // 512KB per buffer
	defaultReadStreamBytesPoolSize                       = 512 * 1024
	defaultReadStreamBytesPoolSizeHigh                   = 1024 * 1024
	defaultReadStreamChanBufferSizeHigh                  = 48
	defaultLiveStreamWriterBytesPoolSizeHigh             = 1024 * 1024
	defaultSkipSmallFlushThreshold                       = 1 * 1024 * 1024
	minSkipSmallFlushThreshold                           = 1024
	defaultDanmakuWriterBufferSize                       = 256 * 1024 // 256KB: absorb busy-room bursts without mid-interval flush
	defaultDanmakuWriterMinPeriodicFlushBytes            = 16 * 1024  // skip tiny periodic flushes that contend with video I/O
	defaultDanmakuWriterFlushPeriodSecs                  = 15
	defaultDanmakuWriterSyncPeriodSecs                   = 0 // Disable periodic sync to reduce SD card wear; data syncs only on Close()
	defaultDanmakuChanBufferSize                         = 256
	defaultDanmakuBytesPoolSize                          = 4 * 1024 // 4KB per danmaku fragment buffer
	defaultDanmakuOverflowPolicy                         = "drop"
	defaultPreviewMediaMaxQueuedBytes                    = 4 * 1024 * 1024 // per preview HTTP viewer outbound queue
)

// for global readonly access
type GlobalReadOnly struct {
	config *Config
}

func (g *GlobalReadOnly) UploadBufferSize() int {
	return g.config.uploadBufferSize
}

func (g *GlobalReadOnly) DownloadBufferSize() int {
	return g.config.downloadBufferSize
}

func (g *GlobalReadOnly) DownloadWriterBufferSize() int {
	return g.config.streamWriterBufferSize
}

func (g *GlobalReadOnly) LiveStreamWriterBufferSize() int {
	return g.config.liveStreamWriterBufferSize
}

func (g *GlobalReadOnly) LiveStreamWriterSyncPeriodSecs() int {
	if g.config.liveStreamWriterSyncPeriod < 0 {
		return defaultLiveStreamWriterSyncPeriodSecs
	}
	return g.config.liveStreamWriterSyncPeriod
}

func (g *GlobalReadOnly) LiveStreamWriterColdCacheReleaseSecs() int {
	if g.config.liveStreamWriterColdCacheReleasePeriod < 0 {
		return 0
	}
	return g.config.liveStreamWriterColdCacheReleasePeriod
}

// ServeCacheIdleReleaseSecs returns idle seconds before dropping page cache after
// playback or download ends. Zero or negative recording cold-release config falls
// back to the default interval so DROP_FILE_PAGE_CACHE is not tied to disabling
// recording cold release.
func (g *GlobalReadOnly) ServeCacheIdleReleaseSecs() int {
	secs := g.LiveStreamWriterColdCacheReleaseSecs()
	if secs <= 0 {
		return defaultLiveStreamWriterColdCacheReleaseSecs
	}
	return secs
}

func (g *GlobalReadOnly) LiveStreamWriterFlushPeriodSecs() int {
	if g.config.liveStreamWriterFlushPeriod <= 0 {
		return defaultLiveStreamWriterFlushPeriodSecs
	}
	return g.config.liveStreamWriterFlushPeriod
}

func (g *GlobalReadOnly) LiveStreamWriterChanBufferSize() int {
	if g.config.liveStreamWriterChanBufferSize <= 0 {
		return defaultLiveStreamWriterChanBufferSize
	}
	return g.config.liveStreamWriterChanBufferSize
}

func (g *GlobalReadOnly) LiveStreamWriterBytesPoolSize() int {
	if g.config.liveStreamWriterBytesPoolSize <= 0 {
		return defaultLiveStreamWriterBytesPoolSize
	}
	return g.config.liveStreamWriterBytesPoolSize
}

func (g *GlobalReadOnly) ReadStreamBytesPoolSize() int {
	if g.config.ReadStreamBytesPoolSize <= 0 {
		return defaultReadStreamBytesPoolSize
	}
	return g.config.ReadStreamBytesPoolSize
}

func (g *GlobalReadOnly) ReadStreamBytesPoolSizeHigh() int {
	if g.config.readStreamBytesPoolSizeHigh <= 0 {
		return defaultReadStreamBytesPoolSizeHigh
	}
	return g.config.readStreamBytesPoolSizeHigh
}

func (g *GlobalReadOnly) ReadStreamChanBufferSizeHigh() int {
	if g.config.readStreamChanBufferSizeHigh <= 0 {
		return defaultReadStreamChanBufferSizeHigh
	}
	return g.config.readStreamChanBufferSizeHigh
}

func (g *GlobalReadOnly) LiveStreamWriterBytesPoolSizeHigh() int {
	if g.config.liveStreamWriterBytesPoolSizeHigh <= 0 {
		return defaultLiveStreamWriterBytesPoolSizeHigh
	}
	return g.config.liveStreamWriterBytesPoolSizeHigh
}

func (g *GlobalReadOnly) SkipSmallFlushThreshold() int {
	if !g.config.skipSmallFlush {
		return minSkipSmallFlushThreshold
	}
	t := g.config.skipSmallFlushThreshold
	if t <= 0 {
		return defaultSkipSmallFlushThreshold
	}
	return max(t, minSkipSmallFlushThreshold)
}

func (g *GlobalReadOnly) SkipSmallFlush() bool {
	return g.config.skipSmallFlush
}

func (g *GlobalReadOnly) SequentialWrite() bool {
	return g.config.sequentialWrite
}

func (g *GlobalReadOnly) DropFilePageCache() bool {
	return g.config.dropFilePageCache
}

func (g *GlobalReadOnly) DanmakuWriterBufferSize() int {
	if g.config.danmakuWriterBufferSize <= 0 {
		return defaultDanmakuWriterBufferSize
	}
	return g.config.danmakuWriterBufferSize
}

func (g *GlobalReadOnly) DanmakuWriterMinPeriodicFlushBytes() int {
	if g.config.danmakuWriterMinPeriodicFlushBytes <= 0 {
		return defaultDanmakuWriterMinPeriodicFlushBytes
	}
	return g.config.danmakuWriterMinPeriodicFlushBytes
}

func (g *GlobalReadOnly) DanmakuWriterFlushPeriodSecs() int {
	if g.config.danmakuWriterFlushPeriod <= 0 {
		return defaultDanmakuWriterFlushPeriodSecs
	}
	return g.config.danmakuWriterFlushPeriod
}

// DanmakuOverflowPolicy returns how the per-room message channel behaves when
// full: "drop" (default) or "block".
func (g *GlobalReadOnly) DanmakuOverflowPolicy() string {
	switch g.config.DanmakuOverflowPolicy {
	case "block":
		return "block"
	case "drop":
		return "drop"
	default:
		return defaultDanmakuOverflowPolicy
	}
}

func (g *GlobalReadOnly) DanmakuWriterSyncPeriodSecs() int {
	if g.config.danmakuWriterSyncPeriod < 0 {
		return defaultDanmakuWriterSyncPeriodSecs
	}
	return g.config.danmakuWriterSyncPeriod
}

func (g *GlobalReadOnly) DanmakuChanBufferSize() int {
	if g.config.danmakuChanBufferSize <= 0 {
		return defaultDanmakuChanBufferSize
	}
	return g.config.danmakuChanBufferSize
}

func (g *GlobalReadOnly) DanmakuBytesPoolSize() int {
	if g.config.danmakuBytesPoolSize <= 0 {
		return defaultDanmakuBytesPoolSize
	}
	return g.config.danmakuBytesPoolSize
}

func (g *GlobalReadOnly) RestAuthEnabled() bool {
	return g.config.Username != "" && g.config.PasswordHash != ""
}

func (g *GlobalReadOnly) ViewerEnabled() bool {
	return g.RestAuthEnabled() && g.config.ViewerUsername != "" && g.config.ViewerPasswordHash != ""
}

func (g *GlobalReadOnly) CloudConvertCheckIntervalSecs() int {
	if g.config.CloudConvertCheckIntervalSecs <= 0 {
		return defaultCloudConvertCheckIntervalSecs
	}
	return g.config.CloudConvertCheckIntervalSecs
}

func (g *GlobalReadOnly) CloudConvertMaxConcurrentDownloads() int {
	if g.config.CloudConvertMaxConcurrentDownloads <= 0 {
		return defaultCloudConvertMaxConcurrentDownloads
	}
	return g.config.CloudConvertMaxConcurrentDownloads
}

func (g *GlobalReadOnly) CloudConvertAllowDuringRecording() bool {
	return g.config.CloudConvertAllowDuringRecording
}

// CloudConvertAllowDuringRecordingMaxActiveRecordings controls when cloudconvert is allowed
// during active recording, but only when CLOUDCONVERT_ALLOW_DURING_RECORDING=true.
// Returns <1 when threshold is disabled (no active-recordings limit).
func (g *GlobalReadOnly) CloudConvertAllowDuringRecordingMaxActiveRecordings() int {
	return g.config.CloudConvertAllowDuringRecordingMaxActiveRecordings
}

func (g *GlobalReadOnly) FFmpegCheckIntervalSecs() int {
	if g.config.FFmpegCheckIntervalSecs <= 0 {
		return defaultFFmpegCheckIntervalSecs
	}
	return g.config.FFmpegCheckIntervalSecs
}

func (g *GlobalReadOnly) FFmpegMaxConcurrentTasks() int {
	if g.config.FFmpegMaxConcurrentTasks <= 0 {
		return defaultFFmpegMaxConcurrentTasks
	}
	return g.config.FFmpegMaxConcurrentTasks
}

func (g *GlobalReadOnly) FFmpegAllowDuringRecording() bool {
	return g.config.FFmpegAllowDuringRecording
}

// FFmpegAllowDuringRecordingMaxActiveRecordings controls when ffmpeg is allowed
// during active recording, but only when FFMPEG_ALLOW_DURING_RECORDING=true.
// Returns <1 when threshold is disabled (no active-recordings limit).
func (g *GlobalReadOnly) FFmpegAllowDuringRecordingMaxActiveRecordings() int {
	return g.config.FFmpegAllowDuringRecordingMaxActiveRecordings
}

func (g *GlobalReadOnly) PreviewMediaMaxQueuedBytes() int {
	if g.config.PreviewMediaMaxQueuedBytes <= 0 {
		return defaultPreviewMediaMaxQueuedBytes
	}
	return g.config.PreviewMediaMaxQueuedBytes
}

// PreviewMediaMaxQueuedBytesFrom resolves the per-preview-connection outbound byte cap.
func PreviewMediaMaxQueuedBytesFrom(cfg *Config) int {
	if cfg == nil || cfg.PreviewMediaMaxQueuedBytes <= 0 {
		return defaultPreviewMediaMaxQueuedBytes
	}
	return cfg.PreviewMediaMaxQueuedBytes
}

func (g *GlobalReadOnly) Validate() error {
	switch g.config.BilibiliLoginMode {
	case "startup", "controller", "anonymous":
	default:
		return fmt.Errorf("配置无效：BILIBILI_LOGIN_MODE 仅支持 startup、controller、anonymous，当前值：%s", g.config.BilibiliLoginMode)
	}
	switch g.config.RecordingRecoveryDuration {
	case "preserve", "reset":
	default:
		return fmt.Errorf("配置无效：RECORDING_RECOVERY_DURATION 仅支持 preserve、reset，当前值：%s", g.config.RecordingRecoveryDuration)
	}
	switch g.config.DanmakuOutputFormat {
	case "jsonl", "xml":
	default:
		return fmt.Errorf("配置无效：DANMAKU_OUTPUT_FORMAT 仅支持 jsonl、xml，当前值：%s", g.config.DanmakuOutputFormat)
	}
	switch g.config.DanmakuOverflowPolicy {
	case "", "drop", "block":
	default:
		return fmt.Errorf("配置无效：DANMAKU_OVERFLOW_POLICY 仅支持 drop、block，当前值：%s", g.config.DanmakuOverflowPolicy)
	}
	if g.config.CloudConvertCheckIntervalSecs <= 0 {
		log.Warnf("CLOUDCONVERT_CHECK_INTERVAL_SECS 无效（%d），使用默认值 %d 秒", g.config.CloudConvertCheckIntervalSecs, defaultCloudConvertCheckIntervalSecs)
	}
	if g.config.CloudConvertMaxConcurrentDownloads <= 0 {
		log.Warnf("CLOUDCONVERT_MAX_CONCURRENT_DOWNLOADS 无效（%d），使用默认值 %d", g.config.CloudConvertMaxConcurrentDownloads, defaultCloudConvertMaxConcurrentDownloads)
	}
	if g.config.CloudConvertAllowDuringRecordingMaxActiveRecordings < 1 {
		log.Debugf("CLOUDCONVERT_ALLOW_DURING_RECORDING_MAX_ACTIVE_RECORDINGS is %d, threshold disabled (no active-recordings limit)", g.config.CloudConvertAllowDuringRecordingMaxActiveRecordings)
	}
	if g.config.FFmpegCheckIntervalSecs <= 0 {
		log.Warnf("FFMPEG_CHECK_INTERVAL_SECS 无效（%d），使用默认值 %d 秒", g.config.FFmpegCheckIntervalSecs, defaultFFmpegCheckIntervalSecs)
	}
	if g.config.FFmpegMaxConcurrentTasks <= 0 {
		log.Warnf("FFMPEG_MAX_CONCURRENT_TASKS 无效（%d），使用默认值 %d", g.config.FFmpegMaxConcurrentTasks, defaultFFmpegMaxConcurrentTasks)
	}
	if g.config.FFmpegAllowDuringRecordingMaxActiveRecordings < 1 {
		log.Debugf("FFMPEG_ALLOW_DURING_RECORDING_MAX_ACTIVE_RECORDINGS is %d, threshold disabled (no active-recordings limit)", g.config.FFmpegAllowDuringRecordingMaxActiveRecordings)
	}
	if g.config.liveStreamWriterSyncPeriod < 0 {
		log.Warnf("LIVE_STREAM_WRITER_SYNC_PERIOD_SECS 无效（%d），使用默认值 %d 秒", g.config.liveStreamWriterSyncPeriod, defaultLiveStreamWriterSyncPeriodSecs)
	}
	if g.config.liveStreamWriterColdCacheReleasePeriod < 0 {
		log.Warnf("LIVE_STREAM_WRITER_COLD_CACHE_RELEASE_SECS 无效（%d），冷缓存释放已关闭", g.config.liveStreamWriterColdCacheReleasePeriod)
	}
	if g.config.liveStreamWriterSyncPeriod > 0 && g.config.liveStreamWriterColdCacheReleasePeriod > 0 {
		log.Warnf(
			"LIVE_STREAM_WRITER_SYNC_PERIOD_SECS（%d）与 LIVE_STREAM_WRITER_COLD_CACHE_RELEASE_SECS（%d）同时启用；以 periodic fsync 为准，冷缓存将在每次 fsync 成功后一并释放（不再按冷释放间隔单独计时）",
			g.config.liveStreamWriterSyncPeriod,
			g.config.liveStreamWriterColdCacheReleasePeriod,
		)
	}
	if g.config.liveStreamWriterFlushPeriod <= 0 {
		log.Warnf("LIVE_STREAM_WRITER_FLUSH_PERIOD_SECS 无效（%d），使用默认值 %d 秒", g.config.liveStreamWriterFlushPeriod, defaultLiveStreamWriterFlushPeriodSecs)
	}
	if g.config.skipSmallFlushThreshold <= 0 {
		log.Warnf("SKIP_SMALL_FLUSH_THRESHOLD 无效（%d），使用默认值 %d 字节", g.config.skipSmallFlushThreshold, defaultSkipSmallFlushThreshold)
	}
	if g.config.readStreamBytesPoolSizeHigh <= 0 {
		log.Warnf("READ_STREAM_BYTES_POOL_SIZE_HIGH 无效（%d），使用默认值 %d 字节", g.config.readStreamBytesPoolSizeHigh, defaultReadStreamBytesPoolSizeHigh)
	}
	if g.config.readStreamChanBufferSizeHigh <= 0 {
		log.Warnf("READ_STREAM_CHAN_BUFFER_SIZE_HIGH 无效（%d），使用默认值 %d", g.config.readStreamChanBufferSizeHigh, defaultReadStreamChanBufferSizeHigh)
	}
	if g.config.liveStreamWriterBytesPoolSizeHigh <= 0 {
		log.Warnf("LIVE_STREAM_WRITER_BYTES_POOL_SIZE_HIGH 无效（%d），使用默认值 %d 字节", g.config.liveStreamWriterBytesPoolSizeHigh, defaultLiveStreamWriterBytesPoolSizeHigh)
	}
	if g.config.danmakuWriterBufferSize <= 0 {
		log.Warnf("DANMAKU_WRITER_BUFFER_SIZE 无效（%d），使用默认值 %d 字节", g.config.danmakuWriterBufferSize, defaultDanmakuWriterBufferSize)
	}
	if g.config.danmakuWriterMinPeriodicFlushBytes <= 0 {
		log.Warnf("DANMAKU_WRITER_MIN_PERIODIC_FLUSH_BYTES 无效（%d），使用默认值 %d 字节", g.config.danmakuWriterMinPeriodicFlushBytes, defaultDanmakuWriterMinPeriodicFlushBytes)
	}
	if g.config.danmakuWriterFlushPeriod <= 0 {
		log.Warnf("DANMAKU_WRITER_FLUSH_PERIOD_SECS 无效（%d），使用默认值 %d 秒", g.config.danmakuWriterFlushPeriod, defaultDanmakuWriterFlushPeriodSecs)
	}
	if g.config.danmakuWriterSyncPeriod < 0 {
		log.Warnf("DANMAKU_WRITER_SYNC_PERIOD_SECS 无效（%d），使用默认值 %d 秒", g.config.danmakuWriterSyncPeriod, defaultDanmakuWriterSyncPeriodSecs)
	}
	if g.config.danmakuChanBufferSize <= 0 {
		log.Warnf("DANMAKU_CHAN_BUFFER_SIZE 无效（%d），使用默认值 %d", g.config.danmakuChanBufferSize, defaultDanmakuChanBufferSize)
	}
	if g.config.danmakuBytesPoolSize <= 0 {
		log.Warnf("DANMAKU_BYTES_POOL_SIZE 无效（%d），使用默认值 %d 字节", g.config.danmakuBytesPoolSize, defaultDanmakuBytesPoolSize)
	}
	if g.config.PreviewMediaMaxQueuedBytes <= 0 {
		log.Warnf("PREVIEW_MEDIA_MAX_QUEUED_BYTES 无效（%d），使用默认值 %d 字节", g.config.PreviewMediaMaxQueuedBytes, defaultPreviewMediaMaxQueuedBytes)
	}
	// Reject protocol-mismatch configs between FRP backend mode and Fiber listener mode.
	if g.config.ServerCrt != "" && g.config.ServerKey != "" && g.config.FRPEnabled && !g.config.FRPHttps {
		return fmt.Errorf("配置无效：SERVER_CRT 和 SERVER_KEY 启用仅 HTTPS 服务器，但 FRP_ENABLED=true 且 FRP_HTTPS=false 会将 FRP 后端配置为 HTTP；协议不匹配会导致 FRP 失败。请设置 FRP_HTTPS=true，或禁用 HTTPS 证书（SERVER_CRT/SERVER_KEY），或禁用 FRP")
	}
	if g.config.FRPEnabled && g.config.FRPHttps && (g.config.ServerCrt == "" || g.config.ServerKey == "") {
		return fmt.Errorf("配置无效：当 FRP_ENABLED=true 且 FRP_HTTPS=true 时，必须同时设置 SERVER_CRT 和 SERVER_KEY 以启用 Fiber HTTPS；否则 FRP HTTPS 后端协议不匹配会导致 FRP 失败。请设置 SERVER_CRT 和 SERVER_KEY，或将 FRP_HTTPS=false，或禁用 FRP")
	}
	if g.config.ProductionMode {
		if err := validateJWTSecret(g.config.JwtSecret, true); err != nil {
			return err
		}
	}
	return nil
}
