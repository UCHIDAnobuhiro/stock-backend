package batch

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	redisv9 "github.com/redis/go-redis/v9"

	"github.com/UCHIDAnobuhiro/stock-backend/internal/app/config"
	"github.com/UCHIDAnobuhiro/stock-backend/internal/app/di"
	"github.com/UCHIDAnobuhiro/stock-backend/internal/feature/candles"
	"github.com/UCHIDAnobuhiro/stock-backend/internal/feature/symbollist"
	infraredis "github.com/UCHIDAnobuhiro/stock-backend/internal/infra/redis"
	"github.com/UCHIDAnobuhiro/stock-backend/internal/shared/clientratelimit"
)

const (
	// candleCacheReinvalidateDelay は取り込み完了から二回目のキャッシュ削除までの待ち時間です。
	// 最後に処理した銘柄について、DBコミット前に古いデータを読んだAPIのFindが
	// キャッシュへの書き込みを終えるまで待つ（Findの読み取り〜SetNXは通常数十ms）。
	candleCacheReinvalidateDelay = 2 * time.Second
	// candleCacheReinvalidateTimeout は二回目のキャッシュ削除に許す最大時間です。
	// 取り込みのctxがタイムアウトしていても削除できるよう、独立したctxで使います。
	candleCacheReinvalidateTimeout = 10 * time.Second
)

// runCandleIngest は TwelveData から株価データを取り込み、終了コード（0 or 1）を返す。
func runCandleIngest(cfg *config.Config, sqlDB *sql.DB) int {
	marketRepo := di.NewMarket(cfg.TwelveData)
	candleRepo := candles.NewRepository(sqlDB)
	symbolRepo := symbollist.NewRepository(sqlDB)
	ingestSymbolRepo := di.NewIngestSymbolAdapter(symbolRepo)
	rateLimiter := clientratelimit.NewRateLimiter(rateLimitPerMinute, time.Minute)

	// Redis接続（ベストエフォート: 接続失敗時はキャッシュ削除なしで続行）
	var rdb *redisv9.Client
	if tmp, err := infraredis.NewRedisClient(cfg.Redis.Host, cfg.Redis.Port, cfg.Redis.Password); err != nil {
		slog.Warn("Redis unavailable, cache invalidation disabled", "error", err)
	} else {
		rdb = tmp
		defer func() {
			if err := rdb.Close(); err != nil {
				slog.Error("Failed to close Redis client", "error", err)
			}
		}()
	}

	// UpsertBatchは対象キーのキャッシュをDELするのみで、再構築は次回Findのcache-miss時に行われる。
	// TTLはDEL失敗時や競合による汚染時に古いキャッシュが残り続けないためのセーフティネット。
	cachedCandleRepo := candles.NewCachingRepository(rdb, cfg.Cache.CandlesTTL, candleRepo, "candles")

	// 取り込みの成否・panicにかかわらず、Upsert済みの銘柄のキャッシュをもう一度削除する（遅延二重削除）。
	// 一回目のDEL（UpsertBatch内）と競合したFindが書き戻した古いキャッシュを除去する。
	defer reinvalidateCandleCache(cachedCandleRepo, candleCacheReinvalidateDelay)

	uc := candles.NewIngestUsecase(marketRepo, cachedCandleRepo, ingestSymbolRepo, rateLimiter)

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.Batch.CandlesTimeoutHours)*time.Hour)
	defer cancel()

	maxFailureRate := cfg.Batch.CandlesMaxFailureRate

	start := time.Now()
	result, err := uc.IngestAll(ctx)
	duration := time.Since(start)

	slog.Info("ingest summary",
		"total", result.Total,
		"succeeded", result.Succeeded,
		"failed", result.Failed,
		"failure_rate", result.FailureRate(),
		"duration", duration.String(),
	)

	if err != nil {
		slog.Error("ingest aborted by fatal error", "error", err)
	} else if shouldFailExit(result, maxFailureRate) {
		slog.Error("ingest failure rate exceeded threshold",
			"failure_rate", result.FailureRate(),
			"threshold", maxFailureRate,
		)
	} else {
		slog.Info("ingest ok")
	}
	return ingestExitCode(result, maxFailureRate, err)
}

// candleCacheReinvalidator は取り込み後の二回目のキャッシュ削除を行います。
type candleCacheReinvalidator interface {
	ReinvalidateAll(ctx context.Context) error
}

// reinvalidateCandleCache は delay だけ待ってから、取り込みで削除したキャッシュキーを再度削除します。
// キャッシュ削除はベストエフォートのため、失敗しても警告ログのみで終了コードには影響させない。
func reinvalidateCandleCache(r candleCacheReinvalidator, delay time.Duration) {
	time.Sleep(delay)

	ctx, cancel := context.WithTimeout(context.Background(), candleCacheReinvalidateTimeout)
	defer cancel()
	if err := r.ReinvalidateAll(ctx); err != nil {
		slog.WarnContext(ctx, "failed to reinvalidate candle cache", "error", err)
	}
}
