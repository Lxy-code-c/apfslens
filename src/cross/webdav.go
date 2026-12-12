package main

import (
	"crypto/subtle"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 只读 WebDAV：给 Windows 一个「按需读取的盘符」，不用装驱动、不用把整卷复制到本机。
//
// Windows 资源管理器自带 WebDAV 客户端（WebClient 服务），`net use Z:
// http://127.0.0.1:端口/` 就能把它挂成一个盘符；访问哪个文件才读哪个文件，
// 不占本机空间，也不用核对待复制的容量。
//
// 只实现读需要的四个方法（OPTIONS / PROPFIND / GET / HEAD），所有写方法一
// 律 405：这个服务不会改盘上的任何字节，挂载之后连"误删"都做不到。

type davHandler struct {
	vol   *apfsVolume
	token string
	user  string

	// 目录列表缓存：资源管理器打开一个目录会连发 PROPFIND(1) + 若干子请求，
	// 每次重走 B 树在大目录上很明显。缓存 5 秒足够。
	mu    sync.Mutex
	cache map[string]davCacheEntry
}

type davCacheEntry struct {
	at   time.Time
	ents []apfsDirEntry
}

const davCacheTTL = 5 * time.Second
const davCacheMax = 64

// PROPFIND 的响应直接拼字符串：encoding/xml 会把「DAV:」前缀在每一个元素上重复
// 声明一遍（xmlns 到处飞），Windows 的 WebDAV 客户端对这种形态最挑。手写一份
// 干净的 multistatus，根元素声明一次命名空间就够了。
func xmlEsc(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

func newDavHandler(vol *apfsVolume, user, token string) *davHandler {
	return &davHandler{vol: vol, user: user, token: token, cache: map[string]davCacheEntry{}}
}

// listDir 带 5 秒缓存；超过上限整表清空（目录列表很小，不值得做 LRU）。
func (h *davHandler) listDir(path string) ([]apfsDirEntry, error) {
	ents, _, err := h.listDirT(path)
	return ents, err
}

// listDirT 与 listDir 相同，额外告诉调用方这次是不是命中了缓存。
// 命中信息会写进 X-Dav-Cache 响应头，方便在真机上确认缓存真的生效。
func (h *davHandler) listDirT(path string) ([]apfsDirEntry, bool, error) {
	h.mu.Lock()
	if e, ok := h.cache[path]; ok && time.Since(e.at) < davCacheTTL {
		h.mu.Unlock()
		return e.ents, true, nil
	}
	h.mu.Unlock()
	ents, err := h.vol.listDir(path, 0)
	if err != nil {
		return nil, false, err
	}
	h.mu.Lock()
	if len(h.cache) >= davCacheMax {
		h.cache = map[string]davCacheEntry{}
	}
	h.cache[path] = davCacheEntry{at: time.Now(), ents: ents}
	h.mu.Unlock()
	return ents, false, nil
}

func (h *davHandler) authorized(r *http.Request) bool {
	if h.token == "" {
		return true
	}
	u, p, ok := r.BasicAuth()
	if !ok || u != h.user {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(p), []byte(h.token)) == 1
}

func (h *davHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="ApfsLens"`)
		http.Error(w, "需要密码", http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case "OPTIONS":
		w.Header().Set("DAV", "1") // 只声明 class 1：没有锁，也没有写
		w.Header().Set("MS-Author-Via", "DAV")
		w.Header().Set("Allow", "OPTIONS, GET, HEAD, PROPFIND")
		w.WriteHeader(http.StatusOK)
	case "PROPFIND":
		h.propfind(w, r)
	case "GET", "HEAD":
		h.get(w, r, r.Method == "HEAD")
	default:
		// PUT / DELETE / MKCOL / MOVE / COPY / PROPPATCH / LOCK 一律拒绝
		w.Header().Set("Allow", "OPTIONS, GET, HEAD, PROPFIND")
		http.Error(w, "这个挂载点是只读的", http.StatusMethodNotAllowed)
	}
}

// apfsPathOf 把 URL 路径还原成卷内路径，并挡掉 ".." 这类穿越。
func apfsPathOf(escaped string) string {
	p := escescapedToPath(escaped)
	if p == "" {
		return "/"
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return ""
		}
	}
	return p
}

func escescapedToPath(esc string) string {
	u, err := url.PathUnescape(esc)
	if err != nil {
		return ""
	}
	u = strings.ReplaceAll(u, "\\", "/")
	if !strings.HasPrefix(u, "/") {
		u = "/" + u
	}
	for strings.Contains(u, "//") {
		u = strings.ReplaceAll(u, "//", "/")
	}
	return u
}

func hrefOf(path string, isDir bool) string {
	segs := strings.Split(strings.TrimPrefix(path, "/"), "/")
	var b strings.Builder
	b.WriteString("/")
	for _, s := range segs {
		if s == "" {
			continue
		}
		b.WriteString(url.PathEscape(s))
		b.WriteString("/")
	}
	if !isDir {
		// 文件不以斜杠结尾
		trim := strings.TrimSuffix(b.String(), "/")
		if trim == "" {
			trim = "/"
		}
		return trim
	}
	return b.String()
}

func (h *davHandler) entryFor(path string) (*apfsStat, *apfsDirEntry, bool) {
	if path == "/" {
		st := &apfsStat{Name: h.vol.Name, Type: "dir"}
		return st, nil, true
	}
	st, err := h.vol.stat(path, 0)
	if err != nil {
		return nil, nil, false
	}
	e := &apfsDirEntry{Name: st.Name, Type: st.Type, Size: st.Size, Mtime: st.Mod}
	return st, e, true
}

func (h *davHandler) propfind(w http.ResponseWriter, r *http.Request) {
	path := apfsPathOf(r.URL.EscapedPath())
	if path == "" {
		http.Error(w, "路径不合法", http.StatusBadRequest)
		return
	}
	st, _, ok := h.entryFor(path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	depth := strings.TrimSpace(r.Header.Get("Depth"))
	if depth == "" {
		depth = "1"
	}

	var b strings.Builder
	b.WriteString(xml.Header)
	b.WriteString(`<multistatus xmlns="DAV:">`)
	add := func(p string, s *apfsStat) {
		isDir := s.Type == "dir"
		b.WriteString("<response><href>")
		b.WriteString(xmlEsc(hrefOf(p, isDir)))
		b.WriteString("</href><propstat><prop><resourcetype>")
		if isDir {
			b.WriteString("<collection/>")
		}
		b.WriteString("</resourcetype><displayname>")
		b.WriteString(xmlEsc(s.Name))
		b.WriteString("</displayname>")
		if !isDir {
			fmt.Fprintf(&b, "<getcontentlength>%d</getcontentlength>", s.Size)
			// ETag 里的引号必须原样出现：客户端会拿它和 GET 响应头比对
			fmt.Fprintf(&b, "<getetag>&quot;%x-%x&quot;</getetag>", s.Size, s.Mod)
			b.WriteString("<getcontenttype>")
			b.WriteString(xmlEsc(mimeOf(s.Name)))
			b.WriteString("</getcontenttype>")
		}
		if s.Mod > 0 {
			b.WriteString("<getlastmodified>")
			b.WriteString(time.Unix(s.Mod, 0).UTC().Format(http.TimeFormat))
			b.WriteString("</getlastmodified>")
		}
		b.WriteString("</prop><status>HTTP/1.1 200 OK</status></propstat></response>")
	}
	// URL 里带名字的，displayname 用请求路径的最后一段更合适（资源管理器按它显示）
	add(path, st)
	if st.Type == "dir" && depth != "0" {
		ents, hit, err := h.listDirT(path)
		w.Header().Set("X-Dav-Cache", map[bool]string{true: "hit", false: "miss"}[hit])
		if err == nil {
			for _, e := range ents {
				child := path
				if child != "/" {
					child += "/"
				}
				child += e.Name
				s2 := &apfsStat{Name: e.Name, Type: e.Type, Size: e.Size, Mod: e.Mtime}
				add(child, s2)
			}
		}
	}
	b.WriteString("</multistatus>")
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = w.Write([]byte(b.String()))
}

func (h *davHandler) get(w http.ResponseWriter, r *http.Request, headOnly bool) {
	path := apfsPathOf(r.URL.EscapedPath())
	if path == "" {
		http.Error(w, "路径不合法", http.StatusBadRequest)
		return
	}
	st, _, ok := h.entryFor(path)
	if !ok || st.Type != "file" {
		http.NotFound(w, r)
		return
	}
	size := int64(st.Size)
	w.Header().Set("Content-Type", mimeOf(st.Name))
	w.Header().Set("Accept-Ranges", "bytes")
	if st.Mod > 0 {
		w.Header().Set("Last-Modified", time.Unix(st.Mod, 0).UTC().Format(http.TimeFormat))
	}
	etag := fmt.Sprintf(`"%x-%x"`, st.Size, st.Mod)
	w.Header().Set("ETag", etag)
	// 资源管理器刷新目录时先用条件请求问一句，没变就不必再读盘
	if inm := r.Header.Get("If-None-Match"); inm != "" && inm == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if ims := r.Header.Get("If-Modified-Since"); ims != "" && st.Mod > 0 && r.Header.Get("If-None-Match") == "" {
		if t, err := http.ParseTime(ims); err == nil && !time.Unix(st.Mod, 0).After(t) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	start, end, partial := parseRange(r.Header.Get("Range"), size)
	if partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		start, end = 0, size-1
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
	}
	if headOnly || size == 0 {
		return
	}
	// 按范围读：直接定位到逻辑偏移对应的数据段，起点之前的数据一个字节都不读。
	if _, err := h.vol.readFileRange(path, 0, start, end-start+1, w); err != nil {
		// 头已经发出去了，只能断开连接让客户端重试
		return
	}
}

// davWriter 按逻辑偏移截取：丢掉前 skip 字节，只写 want 字节。
type davWriter struct {
	w    io.Writer
	skip int64
	want int64
}

func (d *davWriter) Write(p []byte) (int, error) {
	n := len(p)
	if d.skip > 0 {
		if int64(n) <= d.skip {
			d.skip -= int64(n)
			return n, nil
		}
		p = p[d.skip:]
		d.skip = 0
	}
	if d.want <= 0 {
		return n, nil
	}
	if int64(len(p)) > d.want {
		p = p[:d.want]
	}
	if _, err := d.w.Write(p); err != nil {
		return 0, err
	}
	d.want -= int64(len(p))
	return n, nil
}

// parseRange 只处理单区间 Range（资源管理器只用这种）；多区间或不合法就当整段。
func parseRange(h string, size int64) (start, end int64, ok bool) {
	h = strings.TrimSpace(h)
	if !strings.HasPrefix(h, "bytes=") || strings.Contains(h, ",") || size <= 0 {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(h, "bytes=")
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	if parts[0] == "" {
		n, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true
	}
	s, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || s < 0 || s >= size {
		return 0, 0, false
	}
	e := size - 1
	if parts[1] != "" {
		e2, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || e2 < s {
			return 0, 0, false
		}
		if e2 < e {
			e = e2
		}
	}
	return s, e, true
}

func mimeOf(name string) string {
	i := strings.LastIndex(name, ".")
	if i < 0 {
		return "application/octet-stream"
	}
	switch strings.ToLower(name[i+1:]) {
	case "txt", "md", "log", "conf", "ini", "json", "yaml", "yml":
		return "text/plain; charset=utf-8"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "gif":
		return "image/gif"
	case "heic":
		return "image/heic"
	case "mp4", "mov":
		return "video/mp4"
	case "mp3":
		return "audio/mpeg"
	case "pdf":
		return "application/pdf"
	default:
		return "application/octet-stream"
	}
}
