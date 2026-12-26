package main

// 「极端测试」：不测正常路径，专门测边界、超限、失败回滚、畸形输入、批量循环。
//
// 常规单测只证明「按设计用能跑通」，这一组要证明的是：
//   - 极端参数（超长名、几十 MB 文件、一次建上百个文件）要么正确完成，要么明确拒绝；
//   - 失败之后**盘上不留半截改动**（apfsck 仍然退出 0，先前的文件仍能读）；
//   - 任何一个畸形镜像都不能让写入路径 panic（宁可报错）。
//
// 需要 apfsprogs（mkapfs/apfsck）：
//
//	APFS_MKFS=/tmp/apfsprogs/mkapfs/mkapfs APFS_CK=/tmp/apfsprogs/apfsck/apfsck \
//	  go test -run TestX -v

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"
)

// tryWriteOp 用真实引擎跑一次操作并返回错误（不 commit）。测试用。
func tryWriteOp(img string, fn func(w *wEngine) error) error {
	f, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, _ := f.Stat()
	c, err := openAPFSContainer(f, fi.Size())
	if err != nil {
		return err
	}
	if len(c.volumes) == 0 {
		return fmt.Errorf("没有卷")
	}
	w, err := openWEngine(openWDev(f, 0, int(c.bs)), c, c.volumes[0])
	if err != nil {
		return err
	}
	return fn(w)
}

// TestXCreateDeleteCycles 连续 120 个事务（新建→覆盖→删除循环）。
// checkpoint 环就这么大，跑到后面会复用槽位，这一步专门撞环。
func TestXCreateDeleteCycles(t *testing.T) {
	mkfs, ck := apfsTools(t)
	img := newTestImage(t, mkfs)

	for i := 0; i < 120; i++ {
		data := bytes.Repeat([]byte{byte('a' + i%26)}, 1+i*37) // 1~4.4KB，跨越块边界
		writeOp(t, img, func(w *wEngine) error { return w.PutFile("/cycle.bin", data, i > 0) })
		if i%30 == 29 {
			apfsckOK(t, ck, img)
			if got, err := readVerbatim(t, img, "/cycle.bin"); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("第 %d 轮回读不一致：%v", i+1, err)
			}
		}
	}
	apfsckOK(t, ck, img)

	// 最后一轮删掉，再连做 20 次「建了删、删了建」，把删除路径也压进环里。
	writeOp(t, img, func(w *wEngine) error { return w.DeletePath("/cycle.bin") })
	apfsckOK(t, ck, img)
	for i := 0; i < 20; i++ {
		writeOp(t, img, func(w *wEngine) error { return w.PutFile("/flip.bin", []byte("flip"), false) })
		writeOp(t, img, func(w *wEngine) error { return w.DeletePath("/flip.bin") })
	}
	apfsckOK(t, ck, img)
}

// TestXLargeMultiBlockFile 写一个 20 MB 文件（跨 5120 个块）再逐字节回读。
func TestXLargeMultiBlockFile(t *testing.T) {
	mkfs, ck := apfsTools(t)
	img := newTestImage(t, mkfs)

	data := make([]byte, 20<<20)
	rnd := rand.New(rand.NewSource(20261225))
	rnd.Read(data)
	// 文件头尾放标记，便于定位「部分写成功」。
	copy(data, []byte("HEAD-MARK"))
	copy(data[len(data)-9:], []byte("TAIL-MARK"))

	writeOp(t, img, func(w *wEngine) error { return w.PutFile("/big20m.bin", data, false) })
	apfsckOK(t, ck, img)
	got, err := readVerbatim(t, img, "/big20m.bin")
	if err != nil {
		t.Fatalf("回读失败：%v", err)
	}
	if len(got) != len(data) {
		t.Fatalf("回读长度不对：%d vs %d", len(got), len(data))
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("20MB 内容不一致（前 16 字节 %q）", got[:16])
	}

	// 覆盖成 1 字节：20MB 的数据块必须全部回收，卷应该回到接近空的状态。
	writeOp(t, img, func(w *wEngine) error { return w.PutFile("/big20m.bin", []byte("x"), true) })
	apfsckOK(t, ck, img)
	if got, err := readVerbatim(t, img, "/big20m.bin"); err != nil || string(got) != "x" {
		t.Fatalf("缩到 1 字节后回读不对：%v %q", err, got)
	}
}

// TestXNameLengthBoundary 文件名长度上限的边界：正好 255 字节能写，256 字节必须拒绝。
func TestXNameLengthBoundary(t *testing.T) {
	mkfs, ck := apfsTools(t)
	img := newTestImage(t, mkfs)

	ok := "/" + strings.Repeat("a", maxNameLen)
	writeOp(t, img, func(w *wEngine) error { return w.PutFile(ok, []byte("hi"), false) })
	apfsckOK(t, ck, img)
	if got, err := readVerbatim(t, img, ok); err != nil || string(got) != "hi" {
		t.Fatalf("上限 %d 字节的名字写不进去：%v", maxNameLen, err)
	}

	tooLong := "/" + strings.Repeat("b", maxNameLen+1)
	err := func() (e error) {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("超长名导致 panic：%v", r)
			}
		}()
		f, e2 := os.OpenFile(img, os.O_RDWR, 0)
		if e2 != nil {
			return e2
		}
		defer f.Close()
		fi, _ := f.Stat()
		c, e2 := openAPFSContainer(f, fi.Size())
		if e2 != nil {
			return e2
		}
		w, e2 := openWEngine(openWDev(f, 0, int(c.bs)), c, c.volumes[0])
		if e2 != nil {
			return e2
		}
		return w.PutFile(tooLong, []byte("x"), false)
	}()
	if err == nil {
		t.Fatalf("超过上限 %d 字节的名字应该被拒绝", maxNameLen)
	}
	if !strings.Contains(err.Error(), "长") && !strings.Contains(err.Error(), "名字") {
		t.Fatalf("超长名的错误信息不对：%v", err)
	}
	apfsckOK(t, ck, img) // 被拒绝之后盘上不能有任何改动
}

// TestXManyFilesOneDir 往一个目录里塞文件直到 B 树叶子装不下。
// 期望结局：要么建成功，要么明确报「节点剩余空间不足」，且已建文件都能读、结构自洽。
func TestXManyFilesOneDir(t *testing.T) {
	mkfs, ck := apfsTools(t)
	img := newTestImage(t, mkfs)

	writeOp(t, img, func(w *wEngine) error { return w.Mkdir("/bulk") })

	const want = 200
	var lastErr error
	made := 0
	for i := 0; i < want; i++ {
		name := fmt.Sprintf("/bulk/f%03d.txt", i)
		err := func() (e error) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("第 %d 个文件 panic：%v", i, r)
				}
			}()
			f, e := os.OpenFile(img, os.O_RDWR, 0)
			if e != nil {
				return e
			}
			defer f.Close()
			fi, _ := f.Stat()
			c, e := openAPFSContainer(f, fi.Size())
			if e != nil {
				return e
			}
			w, e := openWEngine(openWDev(f, 0, int(c.bs)), c, c.volumes[0])
			if e != nil {
				return e
			}
			if e := w.PutFile(name, []byte("x"), false); e != nil {
				return e
			}
			return w.commit()
		}()
		if err != nil {
			lastErr = err
			break
		}
		made++
	}
	if made == 0 {
		t.Fatalf("一个都没建成就失败了：%v", lastErr)
	}
	t.Logf("一个目录里成功建了 %d 个文件，第 %d 个报：%v", made, made+1, lastErr)
	// 回归底线：catalog 叶节点能分裂之后，64MiB 小卷至少能塞进 100 个文件（分裂前只有 11 个）。
	// 现在卡住的位置是 extentref 树（每文件一条 extent 记录），那棵树还没做分裂。
	if made < 100 {
		t.Fatalf("catalog 分裂退化：只建了 %d 个文件就满了", made)
	}
	apfsckOK(t, ck, img)
	// 已建的文件必须都还能读，且内容对。
	for _, i := range []int{0, made / 2, made - 1} {
		name := fmt.Sprintf("/bulk/f%03d.txt", i)
		if got, err := readVerbatim(t, img, name); err != nil || string(got) != "x" {
			t.Fatalf("%s 回读不对：%v", name, err)
		}
	}
}

// TestXFullVolumeFailsClean 卷被填到装不下：写入必须失败，且失败之后结构完好、
// 先前的文件逐字节不变（这是「整批回滚」最该证明的一条）。
func TestXFullVolumeFailsClean(t *testing.T) {
	mkfs, ck := apfsTools(t)
	img := newTestImage(t, mkfs)

	keep := bytes.Repeat([]byte("KEEP-"), 2000) // 10KB
	writeOp(t, img, func(w *wEngine) error { return w.PutFile("/keep.bin", keep, false) })

	// 64MiB 的卷已经放了 10KB，再先塞一个 50MB 的把空间吃掉大半，然后写 30MB 必然不够。
	fill := make([]byte, 50<<20)
	writeOp(t, img, func(w *wEngine) error { return w.PutFile("/fill.bin", fill, false) })
	apfsckOK(t, ck, img)

	huge := make([]byte, 30<<20)
	err := func() (e error) {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("卷满时 panic：%v", r)
			}
		}()
		f, e := os.OpenFile(img, os.O_RDWR, 0)
		if e != nil {
			return e
		}
		defer f.Close()
		fi, _ := f.Stat()
		c, e := openAPFSContainer(f, fi.Size())
		if e != nil {
			return e
		}
		w, e := openWEngine(openWDev(f, 0, int(c.bs)), c, c.volumes[0])
		if e != nil {
			return e
		}
		if e := w.PutFile("/huge.bin", huge, false); e != nil {
			return e
		}
		return w.commit()
	}()
	if err == nil {
		t.Fatalf("50MB+30MB 写进 64MiB 的卷竟然成功了，说明空间检查失效")
	}
	t.Logf("卷满时的报错：%v", err)
	apfsckOK(t, ck, img)
	if got, e := readVerbatim(t, img, "/keep.bin"); e != nil || !bytes.Equal(got, keep) {
		t.Fatalf("失败写入伤到了已有文件：%v", e)
	}
	if _, e := readVerbatim(t, img, "/huge.bin"); e == nil {
		t.Fatalf("失败写入留下了半个 huge.bin")
	}
}

// TestXPathAbuse 各种畸形路径：全都必须明确报错，且盘上零改动。
func TestXPathAbuse(t *testing.T) {
	mkfs, ck := apfsTools(t)
	img := newTestImage(t, mkfs)

	writeOp(t, img, func(w *wEngine) error { return w.Mkdir("/d") })
	writeOp(t, img, func(w *wEngine) error { return w.PutFile("/d/a.txt", []byte("a"), false) })

	cases := []struct {
		name string
		fn   func(w *wEngine) error
	}{
		{"删卷根", func(w *wEngine) error { return w.DeletePath("/") }},
		{"空路径", func(w *wEngine) error { return w.DeletePath("") }},
		{"父目录不存在", func(w *wEngine) error { return w.PutFile("/no/such/a.txt", []byte("x"), false) }},
		{"重复建目录", func(w *wEngine) error { return w.Mkdir("/d") }},
		{"删非空目录", func(w *wEngine) error { return w.DeletePath("/d") }},
		{"改名到已存在", func(w *wEngine) error { return w.Rename("/d/a.txt", "/d/a.txt") }},
		{"把目录移进自己", func(w *wEngine) error { return w.Rename("/d", "/d/inner") }},
		{"改不存在的文件", func(w *wEngine) error { return w.Rename("/nope.txt", "/nope2.txt") }},
		{"名字是点点", func(w *wEngine) error { return w.PutFile("/..", []byte("x"), false) }},
	}
	for _, c := range cases {
		if err := tryWriteOp(img, c.fn); err == nil {
			t.Fatalf("%s：应该报错", c.name)
		} else {
			t.Logf("%-10s → %v", c.name, err)
		}
	}
	// 上面这些都在 commit 之前失败，所以镜像结构必须还是干净的。
	apfsckOK(t, ck, img)
	if got, err := readVerbatim(t, img, "/d/a.txt"); err != nil || string(got) != "a" {
		t.Fatalf("失败路径伤到了已有文件：%v", err)
	}
}

// TestXFuzzWrittenImageNoPanic 在「已经写过的镜像」上随机改字节，再做写入尝试。
// 判定标准只有一条：不许 panic（报错、拒绝、崩溃恢复都可以接受）。
func TestXFuzzWrittenImageNoPanic(t *testing.T) {
	mkfs, _ := apfsTools(t)
	img := newTestImage(t, mkfs)
	writeOp(t, img, func(w *wEngine) error { return w.Mkdir("/fz") })
	writeOp(t, img, func(w *wEngine) error { return w.PutFile("/fz/x.bin", bytes.Repeat([]byte("Z"), 5000), false) })

	pristine, err := os.ReadFile(img)
	if err != nil {
		t.Fatal(err)
	}
	rnd := rand.New(rand.NewSource(424242))
	for i := 0; i < 300; i++ {
		// 每轮从干净副本恢复，只改 1~8 个字节，位置集中在前 4MB（元数据区）。
		if err := os.WriteFile(img, pristine, 0o644); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(img, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		for k := 0; k < 1+rnd.Intn(8); k++ {
			off := int64(rnd.Intn(4 << 20))
			var b [1]byte
			if _, err := f.ReadAt(b[:], off); err != nil {
				break
			}
			b[0] ^= byte(1 + rnd.Intn(255))
			_, _ = f.WriteAt(b[:], off)
		}
		f.Close()

		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("第 %d 轮畸形镜像导致 panic：%v", i, r)
				}
			}()
			f, err := os.OpenFile(img, os.O_RDWR, 0)
			if err != nil {
				return
			}
			defer f.Close()
			fi, _ := f.Stat()
			c, err := openAPFSContainer(f, fi.Size())
			if err != nil {
				return
			}
			if len(c.volumes) == 0 {
				return
			}
			w, err := openWEngine(openWDev(f, 0, int(c.bs)), c, c.volumes[0])
			if err != nil {
				return
			}
			_ = w.PutFile("/fz/y.bin", []byte("probe"), false)
		}()
	}
	// 恢复成干净镜像，确认测试本身没把基线弄坏。
	if err := os.WriteFile(img, pristine, 0o644); err != nil {
		t.Fatal(err)
	}
}
