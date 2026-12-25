package main

import (
	"embed"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

//go:embed ui.html
var uiFS embed.FS

const appVersion = "1.0.20"

func main() {
	// 写回是破坏性操作，只提供命令行入口，且不弹窗、不开界面。
	// 注意先判长度：不带参数的启动（双击 .app / 桌面快捷方式）os.Args 只有一项，
	// 直接取 os.Args[1] 会 panic —— 这是 GUI 版一启动就崩的原因。
	if len(os.Args) > 1 && os.Args[1] == "--write-back" {
		os.Exit(cliWriteBack(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "--write-put" {
		os.Exit(cliWritePut(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "--write-del" {
		os.Exit(cliWriteDel(os.Args[2:]))
	}
	for i, a := range os.Args[1:] {
		if a == "--write-back" {
			os.Exit(cliWriteBack(os.Args[i+2:]))
		}
	}
	for i, a := range os.Args[1:] {
		if a == "--write-put" {
			os.Exit(cliWritePut(os.Args[i+2:]))
		}
	}
	for i, a := range os.Args[1:] {
		if a == "--write-del" {
			os.Exit(cliWriteDel(os.Args[i+2:]))
		}
	}
	for i, a := range os.Args[1:] {
		if a == "--webdav" {
			os.Exit(cliWebDAV(os.Args[i+2:]))
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		// 端口起不来时给一句人话，不弹命令行。
		notifyFatal("启动失败：无法监听本地端口。\n" + err.Error())
		return
	}
	addr := ln.Addr().(*net.TCPAddr)
	url := fmt.Sprintf("http://127.0.0.1:%d/", addr.Port)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/scan", handleScan)
	mux.HandleFunc("/api/volumes", handleVolumes)
	mux.HandleFunc("/api/list", handleList)
	mux.HandleFunc("/api/file", handleDownload)
	mux.HandleFunc("/api/search", handleSearch)
	mux.HandleFunc("/api/snaps", handleSnaps)
	mux.HandleFunc("/api/sys", handleSys)
	// 根路径必须直接吐界面。以前用 FileServer 会显示一个「ui.html」目录列表，
	// 用户看到的是一行可点的文件名 —— 这就是“还要点文件夹”的来源。
	mux.HandleFunc("/", serveUI)
	srv := &http.Server{Handler: guard(mux), ReadHeaderTimeout: 10 * time.Second}

	go func() {
		_ = srv.Serve(ln)
	}()
	openWindow(url)
	select {}
}

// loopbackHost 判断 Host 头里的主机名是不是本机回环地址。
// 光看 Origin 不够：把任意域名解析到 127.0.0.1（DNS rebinding）后，
// 浏览器发出的 Host 与 Origin 会是攻击者自己的域名，两者自洽，
// 只有钉死「Host 必须是 127.0.0.1 / ::1 / localhost」才能挡住。
func loopbackHost(h string) bool {
	if h == "" {
		return false
	}
	host := h
	if strings.HasPrefix(h, "[") { // [::1]:port
		if i := strings.Index(h, "]"); i > 0 {
			host = h[1:i]
		}
	} else if i := strings.LastIndex(h, ":"); i >= 0 {
		host = h[:i]
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// guard 包一层：① 单个请求里的解析 panic 不能把整个进程带走；
// ② 只接受来自本机同一页面的请求（其它网站页面上的脚本不该能读你的盘）。
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		// Origin 必须与 Host 完全一致（此前用 HasPrefix，端口前缀相同的
		// 其它来源、以及 DNS rebinding 的域名都能混进来）。
		if o := r.Header.Get("Origin"); o != "" {
			u, perr := url.Parse(o)
			if perr != nil || u.Scheme != "http" || !strings.EqualFold(u.Host, r.Host) {
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
		}
		defer func() {
			if v := recover(); v != nil {
				http.Error(w, "解析失败："+fmt.Sprint(v), http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// serveUI 只认界面入口：/、/index.html、/ui.html 都给同一份 ui.html，
// 其它路径一律 404，不再暴露任何文件列表。
func serveUI(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/", "/index.html", "/ui.html":
		b, err := uiFS.ReadFile("ui.html")
		if err != nil {
			http.Error(w, "界面资源缺失", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(b)
	default:
		http.NotFound(w, r)
	}
}

// 用系统默认浏览器当窗口（Linux 走 xdg-open，macOS 走 open），
// 进程本身不带终端：macOS 是 .app，Linux 是桌面快捷方式。
func openWindow(url string) {
	// 自动化自检用：不弹浏览器，只把地址打到标准输出（普通使用不会走到）。
	if os.Getenv("APFSLENS_NO_BROWSER") == "1" {
		fmt.Println(url)
		return
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		if _, err := exec.LookPath("xdg-open"); err == nil {
			cmd = exec.Command("xdg-open", url)
		} else if _, err := exec.LookPath("gio"); err == nil {
			cmd = exec.Command("gio", "open", url)
		}
	}
	if cmd != nil {
		_ = cmd.Start()
	}
}

func notifyFatal(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("zenity"); err == nil {
			_ = exec.Command("zenity", "--error", "--text", msg).Run()
		}
	}
}

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}

func downloadsDir() string {
	return filepath.Join(homeDir(), "Downloads")
}
