package copart

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// loginDebug records what Copart actually answers during Login, enabled by
// COPART_LOGIN_DEBUG=<dir>. Login reports only the on-page text ("Unexpected error
// occurred"), which says nothing about WHY; the XHR that rejected us does. Request
// bodies are never written: the login POST carries the password.
type loginDebug struct {
	dir  string
	mu   sync.Mutex
	f    *os.File
	page *rod.Page
}

func startLoginDebug(page *rod.Page) *loginDebug {
	dir := os.Getenv("COPART_LOGIN_DEBUG")
	if dir == "" {
		return nil
	}
	_ = os.MkdirAll(dir, 0o700)
	f, err := os.Create(filepath.Join(dir, "net.log"))
	if err != nil {
		slog.Warn("login debug disabled", "err", err)
		return nil
	}
	d := &loginDebug{dir: dir, f: f, page: page}
	_ = proto.NetworkEnable{}.Call(page)
	_ = proto.RuntimeEnable{}.Call(page)

	type req struct {
		method, url, typ string
		status           int
		mime             string
	}
	var reqs sync.Map
	go page.EachEvent(
		func(e *proto.NetworkRequestWillBeSent) {
			reqs.Store(e.RequestID, &req{method: e.Request.Method, url: e.Request.URL, typ: string(e.Type)})
		},
		func(e *proto.NetworkResponseReceived) {
			if v, ok := reqs.Load(e.RequestID); ok {
				r := v.(*req)
				r.status, r.mime = e.Response.Status, e.Response.MIMEType
			}
		},
		func(e *proto.NetworkLoadingFinished) {
			v, ok := reqs.Load(e.RequestID)
			if !ok {
				return
			}
			r := v.(*req)
			if !strings.Contains(r.url, "copart.com") || (r.typ != "XHR" && r.typ != "Fetch" && r.typ != "Document") {
				return
			}
			id := e.RequestID
			go func() {
				body := ""
				if res, err := (proto.NetworkGetResponseBody{RequestID: id}).Call(page); err == nil {
					body = res.Body
					if res.Base64Encoded {
						body = "(base64, " + fmt.Sprint(len(body)) + " chars)"
					}
				}
				if r.typ == "Document" && len(body) > 300 {
					body = body[:300]
				} else if len(body) > 3000 {
					body = body[:3000]
				}
				d.log("%s %s %s -> %d %s\n  %s", r.typ, r.method, r.url, r.status, r.mime, body)
			}()
		},
		func(e *proto.NetworkLoadingFailed) {
			if v, ok := reqs.Load(e.RequestID); ok {
				r := v.(*req)
				d.log("FAILED %s %s %s: %s blocked=%s", r.typ, r.method, r.url, e.ErrorText, e.BlockedReason)
			}
		},
		func(e *proto.RuntimeConsoleAPICalled) {
			if e.Type != proto.RuntimeConsoleAPICalledTypeError && e.Type != proto.RuntimeConsoleAPICalledTypeWarning {
				return
			}
			parts := []string{}
			for _, a := range e.Args {
				if a.Value.Nil() {
					parts = append(parts, a.Description)
				} else {
					parts = append(parts, a.Value.String())
				}
			}
			d.log("CONSOLE %s: %s", e.Type, strings.Join(parts, " "))
			// The text is often a minified class name ("B"): dump the object itself.
			for _, a := range e.Args {
				if a.ObjectID == "" {
					continue
				}
				oid := a.ObjectID
				go func() {
					res, err := proto.RuntimeCallFunctionOn{ObjectID: oid, ReturnByValue: true,
						FunctionDeclaration: `function(){ const o={}; try{ for (const k of Object.getOwnPropertyNames(this)) { let v=this[k]; try{ v = typeof v==='object' ? JSON.stringify(v) : String(v) }catch(e){ v=String(v) } o[k]=String(v).slice(0,1500) } o.__ctor=this&&this.constructor&&this.constructor.name; o.__str=String(this).slice(0,500); o.__stack=(this&&this.stack||'').slice(0,1500) }catch(e){ o.__err=String(e) } return JSON.stringify(o) }`,
					}.Call(page)
					if err == nil && res.Result != nil {
						d.log("CONSOLE-OBJ %s", res.Result.Value.String())
					}
				}()
			}
		},
	)()
	return d
}

func (d *loginDebug) log(format string, a ...any) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	fmt.Fprintf(d.f, "[%s] "+format+"\n", append([]any{time.Now().UTC().Format("15:04:05.000")}, a...)...)
}

// fingerprint logs what the page can see about the browser — a UA string that
// disagrees with the client hints or navigator.webdriver is a classic bot tell.
func (d *loginDebug) fingerprint() {
	if d == nil {
		return
	}
	res, err := d.page.Eval(`() => JSON.stringify({ua: navigator.userAgent, webdriver: navigator.webdriver,
		platform: navigator.platform, brands: navigator.userAgentData ? navigator.userAgentData.brands : null,
		uaPlatform: navigator.userAgentData ? navigator.userAgentData.platform : null,
		langs: navigator.languages, plugins: navigator.plugins.length, chrome: typeof window.chrome})`)
	if err == nil {
		d.log("FINGERPRINT %s", res.Value.String())
	}
}

// snapshot writes a screenshot and the rendered HTML (on failure).
func (d *loginDebug) snapshot(tag string) {
	if d == nil {
		return
	}
	if b, err := d.page.Screenshot(true, nil); err == nil {
		_ = os.WriteFile(filepath.Join(d.dir, tag+".png"), b, 0o600)
	}
	if h, err := d.page.HTML(); err == nil {
		_ = os.WriteFile(filepath.Join(d.dir, tag+".html"), []byte(h), 0o600)
	}
	d.log("SNAPSHOT %s written", tag)
}

func (d *loginDebug) close() {
	if d == nil {
		return
	}
	time.Sleep(1500 * time.Millisecond) // let in-flight body fetches land
	d.mu.Lock()
	defer d.mu.Unlock()
	_ = d.f.Close()
}
