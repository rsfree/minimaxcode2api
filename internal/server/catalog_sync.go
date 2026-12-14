package server

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/linguo2625469/minimaxcode2api/internal/modelcat"
)

const (
	catalogFetchTimeout = 15 * time.Second
	catalogRetryDelay   = time.Minute
	catalogMaxBytes     = 4 << 20
)

// catalogClient 只用于拉模型目录：一次小请求，短超时，不参与任何业务链路。
var catalogClient = &http.Client{Timeout: catalogFetchTimeout}

// StartCatalogSync 启动模型目录自动同步。
//
// 为什么是运行时同步而不是再写一份清单：/v1/models 是客户端的能力发现面，
// 而上游随时会加模型（本次 M4 就是这么漏掉的）。静态清单只能等服务端发版，
// 客户端在这段窗口里看不到新模型。上游目录本身还带 ttlSeconds，本来就是一个
// "请定时拉取"的契约。
//
// 失败语义：同步失败只保留现有清单并稍后重试，绝不影响 /v1/models 与对话链路。
func (s *Server) StartCatalogSync() {
	go s.catalogSyncLoop()
}

func (s *Server) catalogSyncLoop() {
	lastErr := ""
	for {
		next, errMsg := s.syncCatalogOnce()
		if errMsg != "" {
			// 同一个错误只打一次：上游长期不可达时不该每分钟刷一行日志。
			if errMsg != lastErr {
				log.Printf("模型目录同步失败（保留现有清单）: %s", errMsg)
				lastErr = errMsg
			}
		} else if lastErr != "" {
			log.Printf("模型目录同步已恢复")
			lastErr = ""
		}
		time.Sleep(next)
	}
}

func (s *Server) syncCatalogOnce() (time.Duration, string) {
	res, err := s.syncCatalog(context.Background())
	if err != nil {
		return res.Next, err.Error()
	}
	return res.Next, ""
}

// RefreshCatalog 立刻向上游拉一次模型目录（面板「刷新」按钮用）。
//
// 后台循环按 ttl 定时拉，面板的刷新若只重读内存快照，上游刚加的模型最多要等
// 一个 ttl 才看得见；这里显式触发一次同步，与后台循环共用同一把锁。
// 失败时保留现有清单，错误原样返回给调用方。
func (s *Server) RefreshCatalog(ctx context.Context) (int, bool, error) {
	res, err := s.syncCatalog(ctx)
	return res.Count, res.Changed, err
}

type catalogSyncResult struct {
	Next    time.Duration
	Count   int
	Changed bool
}

// syncCatalog 拉取并替换一次目录。调用方负责传入的 ctx 生命周期（请求或后台）。
func (s *Server) syncCatalog(parent context.Context) (catalogSyncResult, error) {
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()

	url := s.modelsURL()
	if url == "" {
		return catalogSyncResult{Next: modelcat.MaxRefresh},
			fmt.Errorf("base_url 不含 /llm/ 且未配置 upstream.models_url，无法推导模型目录地址")
	}

	ctx, cancel := context.WithTimeout(parent, catalogFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return catalogSyncResult{Next: catalogRetryDelay}, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := catalogClient.Do(req)
	if err != nil {
		return catalogSyncResult{Next: catalogRetryDelay}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return catalogSyncResult{Next: catalogRetryDelay}, fmt.Errorf("%s 返回 %d", url, resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, catalogMaxBytes))
	if err != nil {
		return catalogSyncResult{Next: catalogRetryDelay}, fmt.Errorf("读取模型目录失败: %w", err)
	}
	models, ttl, err := modelcat.ParseUpstream(raw)
	if err != nil {
		return catalogSyncResult{Next: catalogRetryDelay}, err
	}

	count, changed := modelcat.ReplaceUpstream(models)
	if changed {
		ids := make([]string, 0, len(models))
		for _, m := range models {
			ids = append(ids, m.ID)
		}
		log.Printf("模型目录已同步：%d 个模型（%s），%s 后刷新",
			count, strings.Join(ids, ", "), ttl)
	}
	return catalogSyncResult{Next: ttl, Count: count, Changed: changed}, nil
}

// modelsURL 解析模型目录地址：显式配置优先，否则从 base_url 推导。
//
// 上游的模型目录与 LLM 网关同根：.../mavis/api/v1/llm/v1 -> .../mavis/api/v1/models。
// 推导失败时返回空串（不猜一个可能打错域的地址），同步循环会降级为只使用内置快照。
func (s *Server) modelsURL() string {
	up := s.Cfg.Load().Upstream
	if v := strings.TrimSpace(up.ModelsURL); v != "" {
		return v
	}
	base := strings.TrimRight(strings.TrimSpace(up.BaseURL), "/")
	if i := strings.Index(base, "/llm/"); i > 0 {
		return base[:i] + "/models"
	}
	return ""
}
