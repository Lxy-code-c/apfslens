//go:build windows

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// 按需挂载：把卷做成 127.0.0.1 上的只读 WebDAV，再用系统自带 WebClient 映射盘符
//
// 和旧的「整卷复制到 LOCALAPPDATA 再 subst」相比：
//   - 不占本机空间：读哪个文件才读哪个块，10 GB 卷不会先吃掉 10 GB 临时空间；
//   - 不会被误格式化：这端只认 GET/HEAD/PROPFIND/POST 之外一律 405，写不进去；
//   - 不用装驱动、不用签名，一个 exe 就是全部。
//
// 代价（写进界面和文档，不藏着）：
//   - 依赖系统 WebClient 服务（Windows 默认装好，被精简系统删掉就要手工装）；
//   - 走 HTTP + Basic，资源管理器对大文件是「下载」语义，重度视频剪辑不合适；
//   - 只读，不能往里写（写回走「写回」按钮那条路径）。
// ---------------------------------------------------------------------------

// davBackend 把解析调用包一层：每个请求单独进出容器缓存，靠 apfsGlobalMu
// 串行化，不再长期独占一个卷句柄。
type davBackend struct {
	dev  string
	off  int64
	size int64
	oid  uint64
	name string
}

func (b *davBackend) stat(path string) (*apfsStat, error) {
	var out *apfsStat
	err := withAPFS(b.dev, b.off, b.size, b.oid, func(c *apfsContainer) error {
		v, err := findVolume(c, b.oid)
		if err != nil {
			return err
		}
		st, err := v.stat(path, 0)
		if err != nil {
			return err
		}
		out = st
		return nil
	})
	return out, err
}

func (b *davBackend) list(path string) ([]apfsDirEntry, error) {
	var out []apfsDirEntry
	err := withAPFS(b.dev, b.off, b.size, b.oid, func(c *apfsContainer) error {
		v, err := findVolume(c, b.oid)
		if err != nil {
			return err
		}
		ents, err := v.listDir(path, 0)
		if err != nil {
			return err
		}
		out = ents
		return nil
	})
	return out, err
}

// readRange 只读 [off, off+n)，不碰起点之前的数据。
func (b *davBackend) readRange(path string, off, n int64, w io.Writer) (int64, error) {
	var got int64
	err := withAPFS(b.dev, b.off, b.size, b.oid, func(c *apfsContainer) error {
		v, err := findVolume(c, b.oid)
		if err != nil {
			return err
		}
		got, err = v.readFileRange(path, 0, off, n, w)
		return err
	})
	return got, err
}

type davMount struct {
	Letter      string `json:"letter"`
	URL         string `json:"url"`
	Volume      string `json:"volume"`
	Device      string `json:"device,omitempty"`
	Offset      int64  `json:"offset"`
	FsOid       uint64 `json:"fs_oid"`
	Token       string `json:"token"`
	At          int64  `json:"at"`
	Note        string `json:"note,omitempty"`
	srv         *http.Server
	ln          net.Listener
	shutdowning bool
}

var (
	davMountMu sync.Mutex
	davMounts  = map[string]*davMount{}
)

func davID(letter string) string { return "dav:" + strings.ToUpper(letter) }

func davToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// 盘符：不占用已有盘符，从 Z 往下找。
func pickFreeLetter() (string, error) {
	for c := byte('Z'); c >= byte('D'); c-- {
		l := string(c)
		if !driveVisible(l) {
			return l, nil
		}
	}
	return "", fmt.Errorf("没有空闲盘符可用")
}

func netUsePath(url, user, pass string, letter string) error {
	netExe := filepath.Join(os.Getenv("SystemRoot"), "System32", "net.exe")
	// /persistent:no：不要在重启后留一条指向死端口的映射
	// net use <盘符> <地址> <密码> /user:<用户> /persistent:no —— 密码必须在 /user 之前，
	// 顺序写错的话 net.exe 会把密码当成下一台设备名，报「网络名不再可用」。
	out, err := runHidden(netExe, "use", strings.ToUpper(letter)+":", url, pass, "/user:"+user, "/persistent:no")
	if err != nil {
		msg := strings.TrimSpace(string(out))
		// 1219 = 同一服务器已有不同凭据的会话，85 = 本地设备名已在使用
		if strings.Contains(msg, "1219") || strings.Contains(msg, "85") {
			msg += "（提示：先 net use " + strings.ToUpper(letter) + ": /delete 清掉旧连接再试）"
		}
		return fmt.Errorf("%v %s", err, msg)
	}
	return nil
}

func netDelete(letter string) {
	netExe := filepath.Join(os.Getenv("SystemRoot"), "System32", "net.exe")
	_, _ = runHidden(netExe, "use", strings.ToUpper(letter)+":", "/delete", "/y")
}

// startWebClient 确保 WebClient 服务和 Basic-over-HTTP 都打开。
// 只在本机第一次挂载失败时调用；返回做了哪些改动，界面要如实显示。
func startWebClient() []string {
	var did []string
	scExe := filepath.Join(os.Getenv("SystemRoot"), "System32", "sc.exe")
	if out, err := runHidden(scExe, "query", "WebClient"); err != nil || !strings.Contains(out, "RUNNING") {
		if _, err := runHidden(scExe, "config", "WebClient", "start=", "demand"); err == nil {
			did = append(did, "WebClient 服务设为按需启动")
		}
		if _, err := runHidden(scExe, "start", "WebClient"); err == nil {
			did = append(did, "已启动 WebClient 服务")
		}
	}
	// BasicAuthLevel=2：允许 Basic 认证走非 SSL 连接（不开这一条，net use 直接 59/67 报错）
	regExe := filepath.Join(os.Getenv("SystemRoot"), "System32", "reg.exe")
	key := `HKLM\SYSTEM\CurrentControlSet\Services\WebClient\Parameters`
	if out, err := runHidden(regExe, "query", key, "/v", "BasicAuthLevel"); err != nil || !(strings.Contains(out, "0x2") || strings.Contains(out, "0x3")) {
		if _, err := runHidden(regExe, "add", key, "/v", "BasicAuthLevel", "/t", "REG_DWORD", "/d", "2", "/f"); err == nil {
			did = append(did, "BasicAuthLevel 设为 2")
		}
	}
	return did
}

// apiWebdavMount 启动只读 WebDAV 并把盘符映射上去。
func apiWebdavMount(dev string, off int64, oid uint64, letter string, volName string) string {
	if dev == "" || oid == 0 {
		return jerr("缺少卷信息")
	}
	letter = strings.ToUpper(strings.TrimSpace(strings.TrimSuffix(letter, ":")))
	if letter == "" {
		var err error
		letter, err = pickFreeLetter()
		if err != nil {
			return jerr(err.Error())
		}
	}
	if len(letter) != 1 || letter[0] < 'D' || letter[0] > 'Z' {
		return jerr("盘符必须是 D–Z 单个字母")
	}
	if driveVisible(letter) {
		// 盘符可见但不是我们映射的：可能是上次异常退出留下的残影，也可能是用户的
		// 网络盘/U 盘。不去擅自删别人的映射，但要把怎么办说清楚。
		return jerr("盘符 " + letter + ": 已被占用（可能是上次异常退出的残留映射，或你已有的网络盘）。" +
			"在资源管理器里断开它，或执行 net use " + letter + ": /delete 后再试")
	}

	davMountMu.Lock()
	if m, ok := davMounts[davID(letter)]; ok && m.srv != nil {
		davMountMu.Unlock()
		return jerr("盘符 " + letter + ": 已经由本程序映射，先断开")
	}
	davMountMu.Unlock()

	size := int64(0)
	if fi, err := os.Stat(dev); err == nil && fi.Mode().IsRegular() {
		size = fi.Size()
	}
	back := &davBackend{dev: dev, off: off, size: size, oid: oid, name: volName}
	// 先确认卷能解析（不然端口开了也是 404 一片）
	if _, err := back.stat("/"); err != nil {
		return jerr("这个卷解析不了：" + err.Error())
	}

	tok := davToken()
	h := newDavHandler(back, "apfslens", tok)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return jerr("本地端口监听失败：" + err.Error())
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()

	url := fmt.Sprintf("http://127.0.0.1:%d/", port)
	var note []string
	if err := netUsePath(url, "apfslens", tok, letter); err != nil {
		note = startWebClient()
		if err2 := netUsePath(url, "apfslens", tok, letter); err2 != nil {
			// 失败时可能已经建了半条映射，删干净再报错，别把盘符留成"打不开的死盘"
			netDelete(letter)
			_ = srv.Close()
			msg := "映射盘符失败：" + err2.Error()
			if len(note) > 0 {
				msg += "（已尝试：" + strings.Join(note, "、") + "）"
			} else {
				msg += "（WebClient 服务可能被系统优化关掉了，可在「服务」里启用 WebClient 后重试）"
			}
			return jerr(msg)
		}
	}
	// 局部失败也可能残留半条连接，保证清理干净
	if !driveVisible(letter) {
		netDelete(letter)
		_ = srv.Close()
		return jerr("盘符没有出现：" + letter + ": 映射后不可见，已清理")
	}

	m := &davMount{
		Letter: letter, URL: url, Volume: volName, Device: dev, Offset: off,
		FsOid: oid, Token: tok, At: nowUnix(),
		Note: strings.Join(note, "；"),
		srv:  srv, ln: ln,
	}
	davMountMu.Lock()
	davMounts[davID(letter)] = m
	davMountMu.Unlock()
	notifyDrive(letter, true)
	return jok(map[string]any{
		"letter": letter, "url": url, "note": m.Note, "volume": volName,
	})
}

func apiWebdavUnmount(letter string) string {
	letter = strings.ToUpper(strings.TrimSpace(strings.TrimSuffix(letter, ":")))
	davMountMu.Lock()
	m, ok := davMounts[davID(letter)]
	delete(davMounts, davID(letter))
	davMountMu.Unlock()
	if !ok {
		// 不是我们映射的，就别去动别人的盘符
		return jerr("这不是本程序映射的盘符：" + letter + ":")
	}
	netDelete(letter)
	if m.srv != nil {
		ctx, cancel := contextWithTimeout(time.Second * 3)
		_ = m.srv.Shutdown(ctx) // 正在读的文件给 3 秒收尾，之后直接关
		cancel()
		_ = m.srv.Close()
	}
	notifyDrive(letter, false)
	return jok(map[string]any{"letter": letter})
}

func apiWebdavList() string {
	davMountMu.Lock()
	defer davMountMu.Unlock()
	out := make([]*davMount, 0, len(davMounts))
	for _, m := range davMounts {
		cp := *m
		cp.srv, cp.ln = nil, nil
		out = append(out, &cp)
	}
	b, _ := json.Marshal(map[string]any{"ok": true, "mounts": out})
	return string(b)
}

// closeAllDavMounts 退出前收干净，别留一条指向死端口的映射。
func closeAllDavMounts() {
	davMountMu.Lock()
	list := make([]*davMount, 0, len(davMounts))
	for k, m := range davMounts {
		list = append(list, m)
		delete(davMounts, k)
	}
	davMountMu.Unlock()
	for _, m := range list {
		netDelete(m.Letter)
		if m.srv != nil {
			// 退出时给正在读文件的客户端几秒钟收尾，不要一刀切断
			ctx, cancel := contextWithTimeout(2 * time.Second)
			_ = m.srv.Shutdown(ctx)
			cancel()
			_ = m.srv.Close()
		}
	}
}

// 端口被占/权限不足时给一次明确的失败原因，而不是空转
func davProbe(url, token string) error {
	req, _ := http.NewRequest("PROPFIND", url, strings.NewReader(`<?xml version="1.0"?><propfind xmlns="DAV:"><prop><resourcetype/></prop></propfind>`))
	req.Header.Set("Depth", "0")
	req.SetBasicAuth("apfslens", token)
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMultiStatus {
		return fmt.Errorf("服务自检失败：HTTP %d", resp.StatusCode)
	}
	return nil
}

func contextWithTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

// davProbe 允许界面点「自检」时确认服务真的在应答
func apiWebdavSelfCheck(letter string) string {
	letter = strings.ToUpper(strings.TrimSpace(strings.TrimSuffix(letter, ":")))
	davMountMu.Lock()
	m, ok := davMounts[davID(letter)]
	davMountMu.Unlock()
	if !ok {
		return jerr("没有这个挂载")
	}
	if err := davProbe(m.URL, m.Token); err != nil {
		return jerr(err.Error())
	}
	return jok("自检通过")
}
