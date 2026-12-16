package browser

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

// totalBytes is a process-global egress meter: the sum of on-wire bytes received
// across every page in this process. Each ferret invocation is a single short-lived
// scrape, so a process-global total cleanly captures all traffic — including retries
// and multiple browser launches within one command — with no per-call plumbing.
// Proxies bill on-wire transfer, so this is the figure that drives the bandwidth
// gauge / overage projection (calibrated against DataImpulse's own stats API).
var totalBytes atomic.Int64

// TotalBytes returns on-wire bytes received so far this process. Commands read it
// after the scrape and emit it so the Python caller can attribute GB per provider.
func TotalBytes() int64 { return totalBytes.Load() }

// ResetBytes zeroes the meter (rarely needed; the process is per-scrape anyway).
func ResetBytes() { totalBytes.Store(0) }

type Options struct {
	Headless  bool
	UserAgent string
	Timeout   time.Duration
	// ProxyURL sets a per-browser HTTP proxy (e.g. "http://user:pass@host:port").
	// Required when running on VPS IPs blocked by Imperva/Incapsula (IAAI, sometimes Copart).
	// TODO: wire up via COPART_PROXY_URL / IAAI_PROXY_URL env vars in cmd/ferret.
	ProxyURL string
	// BlockResources drops image/font/media requests at the network layer — a big
	// bandwidth cut for value scrapes (KBB, saleshistory) whose payload is text/JSON,
	// not imagery. DO NOT set for the detail scraper: it downloads lot photos for the
	// vision pass. Off by default.
	BlockResources bool
	// NativeUA keeps Chrome's own identity instead of the fixed Mac/Chrome-124
	// string. Copart's login (reCAPTCHA Enterprise since 2026-12-15) scores the
	// browser, and a Chrome-148-on-Linux engine claiming to be Chrome 124 on a Mac
	// with an EMPTY client-hint brand list is an easy bot. With a real display
	// (Xvfb) no override is sent at all; headless gets the true version with
	// "HeadlessChrome" renamed and matching client hints.
	NativeUA bool
}

type Browser struct {
	rod         *rod.Browser
	opts        Options
	userDataDir string // unique temp dir, removed on Close
}

func New(opts Options) (*Browser, error) {
	if opts.Timeout == 0 {
		opts.Timeout = 30 * time.Second
	}
	if opts.UserAgent == "" {
		opts.UserAgent = defaultUA
	}

	l := launcher.New().
		Headless(opts.Headless).
		Set("disable-blink-features", "AutomationControlled").
		Delete("enable-automation")

	// Use the system Chrome if present (installed via .deb on the server) instead
	// of letting go-rod download its own — the download cache (~/.cache/rod) isn't
	// writable when the FastAPI service runs us as www-data.
	if path, ok := launcher.LookPath(); ok {
		l = l.Bin(path)
	}

	// Unique, writable user-data-dir per launch. go-rod's default (/tmp/rod/...)
	// gets owned by whoever launched first (root via cron) and then blocks the
	// www-data service. os.MkdirTemp is owned by the current user.
	userDataDir, _ := os.MkdirTemp("", "rod-userdata-")
	if userDataDir != "" {
		l = l.UserDataDir(userDataDir)
	}

	// Required when running as root on Linux (VPS/server).
	if runtime.GOOS == "linux" {
		l = l.Set("no-sandbox", "")
	}

	// Authenticated proxy: Chrome can't auth an upstream proxy via --proxy-server
	// (407s, and the CDP Fetch/HandleAuth path stalls connections). The reliable
	// fix is a tiny local relay that injects Proxy-Authorization on every CONNECT
	// and tunnels to the upstream proxy; Chrome points at the relay with no creds.
	if opts.ProxyURL != "" {
		if pu, err := url.Parse(opts.ProxyURL); err == nil && pu.Host != "" && pu.User != nil {
			if local, err := startProxyRelay(pu); err == nil {
				l = l.Proxy("http://" + local)
			} else {
				l = l.Proxy(opts.ProxyURL) // fall back; may 407
			}
		} else {
			l = l.Proxy(opts.ProxyURL) // no creds — Chrome handles it
		}
	}

	u := l.MustLaunch()

	r := rod.New().ControlURL(u)
	if opts.NativeUA {
		// go-rod emulates a default "laptop" device on every page, and that device
		// carries its own Mac/Chrome-114 UA with no client hints — it silently
		// overrides any identity we keep or set.
		r = r.NoDefaultDevice()
	}
	b := r.MustConnect()
	b.MustIgnoreCertErrors(true)

	// Clear any stale cookies from previous sessions
	b.MustSetCookies()

	return &Browser{rod: b, opts: opts, userDataDir: userDataDir}, nil
}

// startProxyRelay listens on a local port and forwards Chrome's connections to
// the upstream proxy, injecting Proxy-Authorization on each CONNECT. Returns the
// local "127.0.0.1:PORT" address. The listener lives for the process lifetime.
func startProxyRelay(upstream *url.URL) (string, error) {
	user := upstream.User.Username()
	pass, _ := upstream.User.Password()
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	upHost := upstream.Host

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go relayConn(c, upHost, auth)
		}
	}()
	return ln.Addr().String(), nil
}

func relayConn(client net.Conn, upHost, auth string) {
	defer client.Close()

	cr := bufio.NewReader(client)
	req, err := http.ReadRequest(cr)
	if err != nil {
		return
	}

	up, err := net.DialTimeout("tcp", upHost, 10*time.Second)
	if err != nil {
		return
	}
	defer up.Close()

	if req.Method == http.MethodConnect {
		// Forward the CONNECT to the upstream proxy with credentials.
		fmt.Fprintf(up, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
			req.Host, req.Host, auth)
		ur := bufio.NewReader(up)
		resp, err := http.ReadResponse(ur, req)
		if err != nil {
			return
		}
		if resp.StatusCode != 200 {
			fmt.Fprintf(client, "HTTP/1.1 %d %s\r\n\r\n", resp.StatusCode, resp.Status)
			return
		}
		fmt.Fprint(client, "HTTP/1.1 200 Connection established\r\n\r\n")
		// Drain any bytes the buffered readers already consumed, then tunnel raw.
		if n := cr.Buffered(); n > 0 {
			b, _ := cr.Peek(n)
			up.Write(b)
		}
		if n := ur.Buffered(); n > 0 {
			b, _ := ur.Peek(n)
			client.Write(b)
		}
		go io.Copy(up, client)
		io.Copy(client, up)
		return
	}

	// Plain HTTP — add auth and forward through the upstream proxy.
	req.Header.Set("Proxy-Authorization", auth)
	if err := req.WriteProxy(up); err != nil {
		return
	}
	go io.Copy(up, client)
	io.Copy(client, up)
}

func (b *Browser) NewPage(url string) (*rod.Page, error) {
	page, err := b.rod.Page(proto.TargetCreateTarget{URL: url})
	if err != nil {
		return nil, err
	}
	// No blanket timeout — scrapers are long-running; use per-operation timeouts.

	// Override UA at the network layer
	if ov := b.uaOverride(); ov != nil {
		if err := page.SetUserAgent(ov); err != nil {
			return nil, err
		}
	}

	// Stealth JS — runs before page scripts so the patches are in place.
	// Eval, NOT MustEval: rod's Must* API PANICS, and a panic here is unrecoverable
	// from the caller's goroutine — it kills the whole process. Copart navigating or
	// closing the target mid-eval ("{-32000 Inspected target navigated or closed}")
	// is a normal race on a slow lot page, and on 2026-08-17 it took down the entire
	// daily run at the detail step: no analysis, no valuations, no report, no upcoming
	// enrich. Every other call in this function already returns its error; this one
	// does now too, so ScrapeDetail's 3-try/fresh-session retry handles it.
	if _, err := page.Eval(stealthJS); err != nil {
		return nil, fmt.Errorf("install stealth JS: %w", err)
	}

	// Egress metering: enable the Network domain and tally on-wire bytes per
	// finished request into the process-global meter. EncodedDataLength is the
	// total bytes received for the request (headers + compressed body) — the same
	// thing the proxy bills. Runs for the page's lifetime in the background.
	if err := (proto.NetworkEnable{}).Call(page); err == nil {
		go page.EachEvent(func(e *proto.NetworkLoadingFinished) {
			totalBytes.Add(int64(e.EncodedDataLength))
		})()
	}

	// Resource blocking: pause only image/font/media requests (the Fetch patterns
	// filter by type, so nothing else is intercepted) and fail them outright. Text/
	// JSON/XHR — where the value tables live — flow untouched. Blocked requests never
	// hit the proxy, so this is a direct bandwidth (and overage) cut.
	if b.opts.BlockResources {
		if err := (proto.FetchEnable{Patterns: []*proto.FetchRequestPattern{
			{ResourceType: proto.NetworkResourceTypeImage, RequestStage: proto.FetchRequestStageRequest},
			{ResourceType: proto.NetworkResourceTypeFont, RequestStage: proto.FetchRequestStageRequest},
			{ResourceType: proto.NetworkResourceTypeMedia, RequestStage: proto.FetchRequestStageRequest},
		}}).Call(page); err == nil {
			go page.EachEvent(func(e *proto.FetchRequestPaused) {
				_ = proto.FetchFailRequest{
					RequestID:   e.RequestID,
					ErrorReason: proto.NetworkErrorReasonBlockedByClient,
				}.Call(page)
			})()
		}
	}

	return page, nil
}

// Rod returns the underlying *rod.Browser for protocol-level calls.
func (b *Browser) Rod() *rod.Browser { return b.rod }

func (b *Browser) Close() {
	b.rod.MustClose()
	if b.userDataDir != "" {
		_ = os.RemoveAll(b.userDataDir)
	}
}

// uaOverride returns the identity to impose on a page, or nil to send none.
func (b *Browser) uaOverride() *proto.NetworkSetUserAgentOverride {
	if !b.opts.NativeUA {
		return &proto.NetworkSetUserAgentOverride{
			UserAgent:      b.opts.UserAgent,
			AcceptLanguage: "en-US,en;q=0.9",
			Platform:       "MacIntel",
		}
	}
	if !b.opts.Headless {
		return nil // a real (virtual) display: Chrome's own identity is consistent
	}
	v, err := proto.BrowserGetVersion{}.Call(b.rod)
	if err != nil {
		return nil
	}
	full := strings.TrimPrefix(v.Product, "HeadlessChrome/")
	full = strings.TrimPrefix(full, "Chrome/")
	major := strings.SplitN(full, ".", 2)[0]
	brands := []*proto.EmulationUserAgentBrandVersion{
		{Brand: "Google Chrome", Version: major}, {Brand: "Chromium", Version: major}, {Brand: "Not_A Brand", Version: "24"},
	}
	fulls := []*proto.EmulationUserAgentBrandVersion{
		{Brand: "Google Chrome", Version: full}, {Brand: "Chromium", Version: full}, {Brand: "Not_A Brand", Version: "24.0.0.0"},
	}
	return &proto.NetworkSetUserAgentOverride{
		UserAgent:      strings.ReplaceAll(v.UserAgent, "HeadlessChrome", "Chrome"),
		AcceptLanguage: "en-US,en;q=0.9",
		Platform:       "Linux x86_64",
		UserAgentMetadata: &proto.EmulationUserAgentMetadata{
			Brands: brands, FullVersionList: fulls, FullVersion: full,
			Platform: "Linux", PlatformVersion: "", Architecture: "x86", Bitness: "64", Model: "", Mobile: false,
		},
	}
}

const defaultUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) " +
	"AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"

// stealthJS patches the page's JS environment to remove automation signals.
// Mirrors the key patches from undetected-chromedriver / puppeteer-extra-stealth.
const stealthJS = `() => {
	// 1. Hide navigator.webdriver
	Object.defineProperty(navigator, 'webdriver', {
		get: () => undefined,
		configurable: true,
	});

	// 2. Restore navigator.plugins to a realistic non-empty list
	if (navigator.plugins.length === 0) {
		Object.defineProperty(navigator, 'plugins', {
			get: () => {
				const plugins = [
					{ name: 'Chrome PDF Plugin', filename: 'internal-pdf-viewer', description: 'Portable Document Format' },
					{ name: 'Chrome PDF Viewer', filename: 'mhjfbmdgcfjbbpaeojofohoefgiehjai', description: '' },
					{ name: 'Native Client', filename: 'internal-nacl-plugin', description: '' },
				];
				plugins.__proto__ = PluginArray.prototype;
				return plugins;
			},
		});
	}

	// 3. Realistic language settings
	Object.defineProperty(navigator, 'languages', {
		get: () => ['en-US', 'en'],
	});

	// 4. Remove Chrome's automation-specific properties from window.chrome
	if (window.chrome && window.chrome.app && window.chrome.app.isInstalled === false) {
		window.chrome.app.isInstalled = undefined;
	}

	// 5. Spoof permissions.query to not reveal headless state
	if (navigator.permissions && navigator.permissions.query) {
		const origQuery = navigator.permissions.query.bind(navigator.permissions);
		navigator.permissions.query = (params) => {
			if (params.name === 'notifications') {
				return Promise.resolve({ state: 'denied', onchange: null });
			}
			return origQuery(params);
		};
	}
}`
