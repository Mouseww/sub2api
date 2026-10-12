package middleware

import (
	"bufio"
	_ "embed"
	"log"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	iputil "github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

//go:embed data/china_cidr.txt
var chinaCIDRData string

// chinaNets holds the compiled China IP networks, loaded once at package init.
var chinaNets = compileChinaNets()

func compileChinaNets() []*net.IPNet {
	var nets []*net.IPNet
	scanner := bufio.NewScanner(strings.NewReader(chinaCIDRData))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		_, network, err := net.ParseCIDR(line)
		if err != nil {
			log.Printf("geo_block: invalid CIDR %q: %v", line, err)
			continue
		}
		nets = append(nets, network)
	}
	return nets
}

// geoBlockCache caches the runtime-configurable settings (enabled flag + whitelist).
type geoBlockCache struct {
	enabled   bool
	whitelist []*net.IPNet
	loadedAt  time.Time
}

const geoBlockCacheTTL = 30 * time.Second

// GeoBlock returns a Gin middleware that blocks mainland China IP requests when
// the GeoBlockEnabled setting is true.
//
// Settings are fetched from settingService and cached for geoBlockCacheTTL.
// Whitelisted IPs/CIDRs bypass the geo-block check.
func GeoBlock(settingService *service.SettingService) gin.HandlerFunc {
	var cache atomic.Pointer[geoBlockCache]

	loadCache := func(c *gin.Context) *geoBlockCache {
		if p := cache.Load(); p != nil && time.Since(p.loadedAt) < geoBlockCacheTTL {
			return p
		}
		settings, err := settingService.GetAllSettings(c.Request.Context())
		if err != nil {
			// 加载失败时沿用旧缓存，若无缓存则默认关闭
			if p := cache.Load(); p != nil {
				return p
			}
			return &geoBlockCache{}
		}
		p := &geoBlockCache{
			enabled:   settings.GeoBlockEnabled,
			whitelist: parseNetworks(settings.GeoBlockWhitelist),
			loadedAt:  time.Now(),
		}
		cache.Store(p)
		return p
	}

	return func(c *gin.Context) {
		cfg := loadCache(c)
		if !cfg.enabled {
			c.Next()
			return
		}

		clientIP := iputil.GetTrustedClientIP(c)

		// 白名单直通
		if matchesNetworks(clientIP, cfg.whitelist) {
			c.Next()
			return
		}

		// 命中中国大陆 CIDR → 拒绝
		if matchesNetworks(clientIP, chinaNets) {
			c.Header("Content-Type", "text/html; charset=utf-8")
			c.AbortWithStatus(http.StatusForbidden)
			_, _ = c.Writer.WriteString(geoBlockHTML)
			return
		}

		c.Next()
	}
}

// parseNetworks 将字符串切片解析为 *net.IPNet 列表，支持单IP和CIDR格式。
func parseNetworks(entries []string) []*net.IPNet {
	var nets []*net.IPNet
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		// 尝试解析为CIDR
		if strings.Contains(entry, "/") {
			_, network, err := net.ParseCIDR(entry)
			if err == nil {
				nets = append(nets, network)
			}
			continue
		}
		// 单IP：转为 /32 或 /128
		ip := net.ParseIP(entry)
		if ip == nil {
			continue
		}
		bits := 32
		if ip.To4() == nil {
			bits = 128
		}
		nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
	}
	return nets
}

// matchesNetworks 检查 IP 字符串是否命中任一网络段。
func matchesNetworks(ipStr string, nets []*net.IPNet) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	for _, network := range nets {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// geoBlockHTML is the 403 page returned to blocked mainland China IPs.
// Styled to match the sub2api frontend (Tailwind-like inline CSS, same color palette).
const geoBlockHTML = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1.0" />
  <title>Access Denied</title>
  <style>
    *, *::before, *::after { box-sizing: border-box; margin: 0; padding: 0; }
    body {
      min-height: 100vh;
      display: flex;
      align-items: center;
      justify-content: center;
      background: #f9fafb;
      font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
      color: #111827;
      padding: 1rem;
      overflow: hidden;
      position: relative;
    }
    .blob {
      position: absolute;
      border-radius: 50%;
      filter: blur(80px);
      pointer-events: none;
    }
    .blob-tr {
      top: -10rem; right: -10rem;
      width: 20rem; height: 20rem;
      background: rgba(99,102,241,.10);
    }
    .blob-bl {
      bottom: -10rem; left: -10rem;
      width: 20rem; height: 20rem;
      background: rgba(99,102,241,.10);
    }
    .card {
      position: relative;
      z-index: 10;
      width: 100%;
      max-width: 28rem;
      text-align: center;
    }
    .icon-wrap {
      display: inline-block;
      position: relative;
      margin-bottom: 2rem;
    }
    .big-num {
      font-size: 9rem;
      font-weight: 700;
      line-height: 1;
      color: #f3f4f6;
      user-select: none;
    }
    .icon-badge {
      position: absolute;
      inset: 0;
      display: flex;
      align-items: center;
      justify-content: center;
    }
    .icon-inner {
      display: flex;
      align-items: center;
      justify-content: center;
      width: 6rem; height: 6rem;
      border-radius: 1rem;
      background: linear-gradient(135deg, #6366f1, #4f46e5);
      box-shadow: 0 8px 24px rgba(99,102,241,.35);
    }
    .icon-inner svg { width: 3rem; height: 3rem; color: #fff; }
    h1 {
      font-size: 1.5rem;
      font-weight: 700;
      margin-bottom: .75rem;
      color: #111827;
    }
    .desc {
      color: #6b7280;
      line-height: 1.6;
      margin-bottom: 2rem;
    }
    .badge {
      display: inline-block;
      background: #fef2f2;
      color: #dc2626;
      border: 1px solid #fecaca;
      border-radius: 9999px;
      font-size: .75rem;
      font-weight: 600;
      padding: .25rem .75rem;
      letter-spacing: .05em;
      margin-bottom: 2rem;
    }
    .footer {
      margin-top: 2rem;
      font-size: .875rem;
      color: #9ca3af;
    }
    @media (prefers-color-scheme: dark) {
      body { background: #0c0c14; color: #f9fafb; }
      .big-num { color: #1f2937; }
      h1 { color: #f9fafb; }
      .desc { color: #9ca3af; }
      .badge { background: #2d1515; color: #f87171; border-color: #7f1d1d; }
      .footer { color: #4b5563; }
    }
  </style>
</head>
<body>
  <div class="blob blob-tr"></div>
  <div class="blob blob-bl"></div>
  <div class="card">
    <div class="icon-wrap">
      <span class="big-num">403</span>
      <div class="icon-badge">
        <div class="icon-inner">
          <svg fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="1.5">
            <path stroke-linecap="round" stroke-linejoin="round"
              d="M12 9v3.75m-9.303 3.376c-.866 1.5.217 3.374 1.948 3.374h14.71c1.73 0
                 2.813-1.874 1.948-3.374L13.949 3.378c-.866-1.5-3.032-1.5-3.898
                 0L2.697 16.126zM12 15.75h.007v.008H12v-.008z" />
          </svg>
        </div>
      </div>
    </div>
    <span class="badge">GEO_BLOCK</span>
    <h1>Access Denied</h1>
    <p class="desc">
      This service is not available in your region.<br/>
      该服务在您所在的地区不可用。
    </p>
    <p class="footer">HTTP 403 Forbidden</p>
  </div>
</body>
</html>`
