package main

// 「真写入」的测试。
//
// 纯单元测试不依赖外部工具；集成测试需要 mkapfs 与 apfsck
// （linux-apfs/apfsprogs），用环境变量给出路径才跑：
//
//	APFS_MKFS=/tmp/apfsprogs/mkapfs/mkapfs \
//	APFS_CK=/tmp/apfsprogs/apfsck/apfsck go test -run TestApfsWrite -v
//
// 集成测试的判定口径是 apfsck 静默退出 0（文件系统结构自洽）
// 加上只读解析层回读内容一致（数据真的写对了）。

import (
	"bytes"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestDrecHashAsciiOnly(t *testing.T) {
	h, err := drecHash("hello.txt")
	if err != nil {
		t.Fatalf("ASCII 名字不该报错：%v", err)
	}
	if h == 0 {
		t.Fatalf("哈希不该是 0")
	}
	// 同一个名字必须稳定，大小写不同必须不同（大小写敏感卷靠这个区分）。
	h2, _ := drecHash("hello.txt")
	if h != h2 {
		t.Fatalf("同一名字两次哈希不一致：%08x vs %08x", h, h2)
	}
	h3, _ := drecHash("Hello.txt")
	if h == h3 {
		t.Fatalf("大小写不同却哈希相同：%08x", h)
	}
	// 非 ASCII 目前明确不支持，必须报错而不是悄悄写坏目录项。
	if _, err := drecHash("中文.txt"); err == nil {
		t.Fatalf("非 ASCII 名字应当被拒绝")
	}
}

func TestCRC32CKnownVector(t *testing.T) {
	// CRC-32C 的标准校验值：字符串 "123456789" → 0xE3069283。
	// apfsCRC32C 不做事后取反，所以用「初值取反 + 结果取反」的方式对上标准值。
	crc := apfsCRC32C(0xFFFFFFFF, []byte("123456789"))
	if got := ^crc; got != 0xE3069283 {
		t.Fatalf("CRC32C 校验值不对：%08x，期望 e3069283", got)
	}
}

func TestSplitPath(t *testing.T) {
	dir, name, err := splitPath("/a/b/c.txt")
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if name != "c.txt" || dir != "a/b" {
		t.Fatalf("结果不对：dir=%q name=%q", dir, name)
	}
	// 根目录下的文件：父目录为空字符串。
	if dir, name, err = splitPath("/hello.txt"); err != nil || dir != "" || name != "hello.txt" {
		t.Fatalf("根下文件解析不对：%v dir=%q name=%q", err, dir, name)
	}
	// 结尾多余的斜杠会被去掉，不会产生空名字。
	if _, name, err = splitPath("/a/"); err != nil || name != "a" {
		t.Fatalf("结尾斜杠处理不对：%v name=%q", err, name)
	}
	if _, _, err := splitPath("/"); err == nil {
		t.Fatalf("根路径应当被拒绝")
	}
	if _, _, err := splitPath(""); err == nil {
		t.Fatalf("空路径应当被拒绝")
	}
}

// ---------- 集成测试 ----------

func apfsTools(t *testing.T) (mkfs, ck string) {
	t.Helper()
	mkfs, ck = os.Getenv("APFS_MKFS"), os.Getenv("APFS_CK")
	if mkfs == "" || ck == "" {
		t.Skip("未设置 APFS_MKFS / APFS_CK，跳过集成测试")
	}
	if _, err := os.Stat(mkfs); err != nil {
		t.Skipf("mkapfs 不可用：%v", err)
	}
	if _, err := os.Stat(ck); err != nil {
		t.Skipf("apfsck 不可用：%v", err)
	}
	return mkfs, ck
}

func newTestImage(t *testing.T, mkfs string) string {
	t.Helper()
	img := filepath.Join(t.TempDir(), "t.img")
	f, err := os.Create(img)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(64 << 20); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if out, err := exec.Command(mkfs, "-L", "TEST", img).CombinedOutput(); err != nil {
		t.Fatalf("mkapfs 失败：%v %s", err, out)
	}
	return img
}

func apfsckOK(t *testing.T, ck, img string) {
	t.Helper()
	out, err := exec.Command(ck, img).CombinedOutput()
	if err != nil {
		t.Fatalf("apfsck 不通过：%v\n%s", err, out)
	}
}

func writeOp(t *testing.T, img string, fn func(w *wEngine) error) {
	t.Helper()
	f, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fi, _ := f.Stat()
	size := fi.Size()
	c, err := openAPFSContainer(io.NewSectionReader(f, 0, size), size)
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if len(c.volumes) == 0 {
		t.Fatal("没有卷")
	}
	d := openWDev(f, 0, int(c.bs))
	w, err := openWEngine(d, c, c.volumes[0])
	if err != nil {
		t.Fatalf("准备写入失败：%v", err)
	}
	if err := fn(w); err != nil {
		t.Fatalf("操作失败：%v", err)
	}
	if err := w.commit(); err != nil {
		t.Fatalf("提交失败：%v", err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
}

// opaqueDev 只把 ReadAt/WriteAt/Sync 暴露给引擎，不暴露 *os.File。
// Windows 图形界面版的设备句柄不是 *os.File（是 winDevice），
// 这个用例保证写入引擎不偷偷依赖文件类型。
type opaqueDev struct{ f *os.File }

func (o opaqueDev) ReadAt(p []byte, off int64) (int, error)  { return o.f.ReadAt(p, off) }
func (o opaqueDev) WriteAt(p []byte, off int64) (int, error) { return o.f.WriteAt(p, off) }
func (o opaqueDev) Sync() error                              { return o.f.Sync() }

// writeOpOpaque 跟 writeOp 一样，但把设备包成不透明后端（模拟 Windows 侧）。
func writeOpOpaque(t *testing.T, img string, fn func(w *wEngine) error) {
	t.Helper()
	f, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fi, _ := f.Stat()
	size := fi.Size()
	// 解析也走这个不透明后端：Windows 侧就是这样，同一句柄既能读也能写。
	c, err := openAPFSContainer(opaqueDev{f}, size)
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if len(c.volumes) == 0 {
		t.Fatal("没有卷")
	}
	w, err := openWEngine(openWDev(opaqueDev{f}, 0, int(c.bs)), c, c.volumes[0])
	if err != nil {
		t.Fatalf("准备写入失败：%v", err)
	}
	if err := fn(w); err != nil {
		t.Fatalf("操作失败：%v", err)
	}
	if err := w.commit(); err != nil {
		t.Fatalf("提交失败：%v", err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
}

// TestApfsWriteZeroSizeContainer 复现图形界面的入参：withAPFS/openWinDeviceRW 都是
// size=0（表示「整块设备」），容器解析出来的 c.size 就是 0，引擎会以为没空间。
// 界面走的那条路要把 c.size 按 blockCnt*bs 补齐，这里验证补齐后能正常写。
func TestApfsWriteZeroSizeContainer(t *testing.T) {
	mkfs, ck := apfsTools(t)
	img := newTestImage(t, mkfs)

	f, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c, err := openContainerLocked(f, 0)
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if c.size != 0 {
		t.Fatalf("前提不成立：c.size=%d", c.size)
	}
	c.size = int64(c.blockCnt) * int64(c.bs)
	if c.size <= 0 {
		t.Fatalf("补齐后尺寸仍不对：%d", c.size)
	}
	if len(c.volumes) == 0 {
		t.Fatal("没有卷")
	}
	w, err := openWEngine(openWDev(f, 0, int(c.bs)), c, c.volumes[0])
	if err != nil {
		t.Fatalf("准备写入失败：%v", err)
	}
	if err := w.PutFile("/zero.bin", []byte("size-from-nxsb\n"), false); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if err := w.commit(); err != nil {
		t.Fatalf("提交失败：%v", err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	apfsckOK(t, ck, img)
	if got, err := readVerbatim(t, img, "/zero.bin"); err != nil || string(got) != "size-from-nxsb\n" {
		t.Fatalf("回读不对：%v %q", err, got)
	}
}

// TestApfsWriteNonFileBackend 用「不是 *os.File 的设备对象」跑一整套写操作：
// 新建目录 → 写文件进去 → 改名 → 删文件 → 删目录。这是 Windows 图形界面
// 版实际走的那条路径（winDevice 不是 *os.File）。
func TestApfsWriteNonFileBackend(t *testing.T) {
	mkfs, ck := apfsTools(t)
	img := newTestImage(t, mkfs)

	writeOpOpaque(t, img, func(w *wEngine) error { return w.Mkdir("/gui") })
	apfsckOK(t, ck, img)

	data := []byte("hello from gui path\n")
	writeOpOpaque(t, img, func(w *wEngine) error { return w.PutFile("/gui/a.txt", data, false) })
	apfsckOK(t, ck, img)
	if got, err := readVerbatim(t, img, "/gui/a.txt"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("回读不对：%v %q", err, got)
	}

	writeOpOpaque(t, img, func(w *wEngine) error { return w.Rename("/gui/a.txt", "/gui/b.txt") })
	apfsckOK(t, ck, img)
	if _, err := readVerbatim(t, img, "/gui/a.txt"); err == nil {
		t.Fatalf("改名后旧名字还能读到")
	}
	if got, err := readVerbatim(t, img, "/gui/b.txt"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("改名后回读不对：%v", err)
	}

	writeOpOpaque(t, img, func(w *wEngine) error { return w.DeletePath("/gui/b.txt") })
	writeOpOpaque(t, img, func(w *wEngine) error { return w.DeletePath("/gui") })
	apfsckOK(t, ck, img)
	if _, err := readVerbatim(t, img, "/gui/b.txt"); err == nil {
		t.Fatalf("删除后还能读到")
	}
}

func readVerbatim(t *testing.T, img, path string) ([]byte, error) {
	t.Helper()
	f, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fi, _ := f.Stat()
	return readBackFile(f, 0, fi.Size(), path)
}

func TestApfsWritePutReplaceDelete(t *testing.T) {
	mkfs, ck := apfsTools(t)
	img := newTestImage(t, mkfs)

	data := bytes.Repeat([]byte("apfslens-write\n"), 400) // 6000 字节，跨两个块
	writeOp(t, img, func(w *wEngine) error { return w.PutFile("/t1.bin", data, false) })
	apfsckOK(t, ck, img)
	got, err := readVerbatim(t, img, "/t1.bin")
	if err != nil {
		t.Fatalf("回读失败：%v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("回读内容不一致：%d vs %d 字节", len(got), len(data))
	}

	// 不改大小以外的覆盖：尺寸变小，旧数据块必须释放，父目录子项数不能变。
	small := []byte("x")
	writeOp(t, img, func(w *wEngine) error { return w.PutFile("/t1.bin", small, true) })
	apfsckOK(t, ck, img)
	if got, err := readVerbatim(t, img, "/t1.bin"); err != nil || !bytes.Equal(got, small) {
		t.Fatalf("覆盖后回读不对：%v %q", err, got)
	}

	// 删除：目录项、inode、扩展记录、数据块位图都要一起收回。
	writeOp(t, img, func(w *wEngine) error { return w.DeletePath("/t1.bin") })
	apfsckOK(t, ck, img)
	if _, err := readVerbatim(t, img, "/t1.bin"); err == nil {
		t.Fatalf("删除后仍能读到文件")
	}

	// 删除后同名重建（会被当成新文件）。
	writeOp(t, img, func(w *wEngine) error { return w.PutFile("/t1.bin", data, false) })
	apfsckOK(t, ck, img)
	if got, err := readVerbatim(t, img, "/t1.bin"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("重建后回读不对：%v", err)
	}
}

func TestApfsWriteRefusesExisting(t *testing.T) {
	mkfs, _ := apfsTools(t)
	img := newTestImage(t, mkfs)
	writeOp(t, img, func(w *wEngine) error { return w.PutFile("/a.txt", []byte("1"), false) })

	f, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fi, _ := f.Stat()
	c, err := openAPFSContainer(io.NewSectionReader(f, 0, fi.Size()), fi.Size())
	if err != nil {
		t.Fatal(err)
	}
	d := openWDev(f, 0, int(c.bs))
	w, err := openWEngine(d, c, c.volumes[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := w.PutFile("/a.txt", []byte("2"), false); err == nil {
		t.Fatalf("已存在的文件不加 replace 时应当被拒绝")
	}
}

func TestApfsWriteEmptyFile(t *testing.T) {
	mkfs, ck := apfsTools(t)
	img := newTestImage(t, mkfs)
	writeOp(t, img, func(w *wEngine) error { return w.PutFile("/empty.bin", nil, false) })
	apfsckOK(t, ck, img)
	got, err := readVerbatim(t, img, "/empty.bin")
	if err != nil {
		t.Fatalf("回读失败：%v", err)
	}
	if len(got) != 0 {
		t.Fatalf("空文件读出了 %d 字节", len(got))
	}
}

// 畸形镜像不得 panic：随机改字节后，写入路径要么拒绝、要么正常返回。
// 畸形镜像不得 panic：随机改字节 / 把元数据区整段填 0xFF 后，
// 写入路径要么拒绝、要么正常返回，绝不能把进程打崩。
func TestApfsWriteCorruptImageNoPanic(t *testing.T) {
	src := os.Getenv("APFS_SEED_IMG")
	if src == "" {
		mkfs, _ := apfsTools(t)
		src = newTestImage(t, mkfs)
	}
	img := t.TempDir() + "/c.img"
	if b, err := os.ReadFile(src); err == nil {
		if err := os.WriteFile(img, b, 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		t.Fatal(err)
	}
	f, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fi, _ := f.Stat()
	size := fi.Size()
	rnd := rand.New(rand.NewSource(7))
	for i := 0; i < 200; i++ {
		off := int64(rnd.Intn(int(size)))
		if rnd.Intn(4) != 0 {
			off = int64(rnd.Intn(2 << 20))
		}
		var old [1]byte
		if _, err := f.ReadAt(old[:], off); err != nil {
			continue
		}
		if _, err := f.WriteAt([]byte{byte(rnd.Intn(256))}, off); err != nil {
			continue
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("改坏偏移 %d 后 panic：%v", off, r)
				}
			}()
			c, err := openAPFSContainer(io.NewSectionReader(f, 0, size), size)
			if err != nil || len(c.volumes) == 0 {
				return
			}
			v := c.volumes[0]
			if v.OpenErr != "" {
				return
			}
			w, err := openWEngine(openWDev(f, 0, int(c.bs)), c, v)
			if err != nil {
				return
			}
			_ = w.PutFile("/x.txt", []byte("hi"), false)
		}()
		if _, err := f.WriteAt(old[:], off); err != nil {
			t.Fatal(err)
		}
	}
	// 第二轮：把元数据区里的 8 字节整段填成 0xFF，专门打节点头与计数。
	for i := 0; i < 200; i++ {
		off := int64(rnd.Intn(512 << 10))
		old := make([]byte, 8)
		if _, err := f.ReadAt(old, off); err != nil {
			continue
		}
		bad := make([]byte, 8)
		for j := range bad {
			bad[j] = 0xFF
		}
		if _, err := f.WriteAt(bad, off); err != nil {
			continue
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("把偏移 %d 的 8 字节填 0xFF 后 panic：%v", off, r)
				}
			}()
			c, err := openAPFSContainer(io.NewSectionReader(f, 0, size), size)
			if err != nil || len(c.volumes) == 0 {
				return
			}
			v := c.volumes[0]
			if v.OpenErr != "" {
				return
			}
			w, err := openWEngine(openWDev(f, 0, int(c.bs)), c, v)
			if err != nil {
				return
			}
			_ = w.PutFile("/x.txt", []byte("hi"), false)
		}()
		if _, err := f.WriteAt(old, off); err != nil {
			t.Fatal(err)
		}
	}
}

func TestApfsWriteMkdirRenameRmdir(t *testing.T) {
	mkfs, ck := apfsTools(t)
	img := newTestImage(t, mkfs)
	data := []byte("hello apfs dir\n")

	// 建目录
	writeOp(t, img, func(w *wEngine) error { return w.Mkdir("/docs") })
	apfsckOK(t, ck, img)

	// 目录里建文件
	writeOp(t, img, func(w *wEngine) error { return w.PutFile("/docs/a.txt", data, false) })
	apfsckOK(t, ck, img)

	// 同目录改名
	writeOp(t, img, func(w *wEngine) error { return w.Rename("/docs/a.txt", "/docs/b.txt") })
	apfsckOK(t, ck, img)
	if _, err := readVerbatim(t, img, "/docs/a.txt"); err == nil {
		t.Fatalf("改名后旧路径仍在")
	}
	if got, err := readVerbatim(t, img, "/docs/b.txt"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("改名后内容不对：%v", err)
	}

	// 跨目录移动（文件挪回根）
	writeOp(t, img, func(w *wEngine) error { return w.Rename("/docs/b.txt", "/b.txt") })
	apfsckOK(t, ck, img)
	if got, err := readVerbatim(t, img, "/b.txt"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("跨目录移动后内容不对：%v", err)
	}

	// 目录改名（此时 /docs 已空）
	writeOp(t, img, func(w *wEngine) error { return w.Rename("/docs", "/documents") })
	apfsckOK(t, ck, img)
	if _, err := readVerbatim(t, img, "/documents/b2.txt"); err == nil {
		t.Fatalf("不存在的文件居然读到了")
	}

	// 非空目录不能删
	writeOp(t, img, func(w *wEngine) error { return w.PutFile("/documents/c.txt", data, false) })
	apfsckOK(t, ck, img)
	if err := func() error {
		f, err := os.OpenFile(img, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		fi, _ := f.Stat()
		c, err := openAPFSContainer(io.NewSectionReader(f, 0, fi.Size()), fi.Size())
		if err != nil {
			t.Fatal(err)
		}
		w, err := openWEngine(openWDev(f, 0, int(c.bs)), c, c.volumes[0])
		if err != nil {
			t.Fatal(err)
		}
		return w.DeletePath("/documents")
	}(); err == nil {
		t.Fatalf("非空目录应当拒绝删除")
	}

	// 清空后删目录
	writeOp(t, img, func(w *wEngine) error { return w.DeletePath("/documents/c.txt") })
	writeOp(t, img, func(w *wEngine) error { return w.DeletePath("/documents") })
	apfsckOK(t, ck, img)
}

func TestInodeNameRoundTrip(t *testing.T) {
	v, err := wInodeVal(77, 2, 0x8000|0o644, "old.txt", 10, 4096, 123, inodeNoRsrc)
	if err != nil {
		t.Fatal(err)
	}
	nv, err := setInodeName(v, "a-much-longer-new-name.txt")
	if err != nil {
		t.Fatal(err)
	}
	// 除了名字，其它头部字节必须原样
	if !bytes.Equal(v[:92], nv[:92]) {
		t.Fatalf("改名动到了 inode 头")
	}
	// 名字段里能读到新名字（NAME 字段数据以 0 结尾）
	if !bytes.Contains(nv, []byte("a-much-longer-new-name.txt\x00")) {
		t.Fatalf("新名字没写进去")
	}
	if bytes.Contains(nv, []byte("old.txt\x00")) {
		t.Fatalf("旧名字还留着")
	}
	// 再改回短名字也不该出错
	back, err := setInodeName(nv, "s")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(back, []byte("s\x00")) || bytes.Contains(back, []byte("old.txt")) {
		t.Fatalf("再改回短名字失败")
	}
}
