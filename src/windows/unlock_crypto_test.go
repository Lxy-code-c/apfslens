//go:build windows

package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	fde "github.com/go-fde/apfs"
)

// testRW 是测试用的块设备包装：读走原文件，写直接拒绝（真实设备层也一样只读）。
type testRW struct {
	f *os.File
}

func (t *testRW) ReadAt(p []byte, off int64) (int, error) { return t.f.ReadAt(p, off) }
func (t *testRW) WriteAt(p []byte, off int64) (int, error) {
	return 0, errors.New("只读测试设备")
}
func (t *testRW) Close() error { return nil }

// splicedReader 的路由是加密解锁的核心：块 0（以及 checkpoint 描述区）必须走明文，
// 其余走解密视图。路由算错，整条解锁链路就永远失败，而真机上极难定位。
func TestSplicedReaderRoutesPlainAndDecrypted(t *testing.T) {
	bs := 4096
	var rawHits, decHits []int64
	raw := readerFunc(func(p []byte, off int64) (int, error) {
		rawHits = append(rawHits, off)
		for i := range p {
			p[i] = 'R'
		}
		return len(p), nil
	})
	dec := readerFunc(func(p []byte, off int64) (int, error) {
		decHits = append(decHits, off)
		for i := range p {
			p[i] = 'D'
		}
		return len(p), nil
	})
	s := &splicedReader{raw: raw, dec: dec, plainBlocks: 1}
	buf := make([]byte, 4)

	if _, err := s.ReadAt(buf, 0); err != nil || string(buf) != "RRRR" {
		t.Fatalf("块 0 应走明文，得到 %q err=%v", buf, err)
	}
	if _, err := s.ReadAt(buf, int64(bs)); err != nil || string(buf) != "DDDD" {
		t.Fatalf("块 1 应走解密视图，得到 %q err=%v", buf, err)
	}

	// checkpoint 描述区：从 plainFrom 起、共 plainCount 块，也必须走明文
	s2 := &splicedReader{raw: raw, dec: dec, plainBlocks: 1, plainFrom: 3, plainCount: 2}
	if _, err := s2.ReadAt(buf, int64(3*bs)); err != nil || string(buf) != "RRRR" {
		t.Fatalf("描述区首块应走明文，得到 %q", buf)
	}
	if _, err := s2.ReadAt(buf, int64(4*bs)); err != nil || string(buf) != "RRRR" {
		t.Fatalf("描述区末块应走明文，得到 %q", buf)
	}
	if _, err := s2.ReadAt(buf, int64(5*bs)); err != nil || string(buf) != "DDDD" {
		t.Fatalf("描述区之后应走解密视图，得到 %q", buf)
	}
}

type readerFunc func(p []byte, off int64) (int, error)

func (f readerFunc) ReadAt(p []byte, off int64) (int, error) { return f(p, off) }

// 用真实的 keybag 流程做一次端到端验证：造一个加密容器、用正确口令解开、
// 读回明文；同时确认错误口令一定被拒。这条路径在真机上需要一台 Mac 格式化的加密盘，
// 用它把「密码错了当对」「口令对了读不出」两类事故钉死在测试里。
func TestFileVaultKeybagRoundTrip(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "fde.img")
	f, err := os.OpenFile(img, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	const size = 4 << 20
	if err := f.Truncate(size); err != nil {
		f.Close()
		t.Fatal(err)
	}
	// FormatOn 写出 NXSB 与 keybag 块；紧随其后的块（keybag 占用 1~7）不能碰，
	// 从块 8 开始才安全。
	dev, err := fde.FormatOn(f, []byte("pw-123456"))
	if err != nil {
		f.Close()
		t.Fatalf("生成加密容器失败：%v", err)
	}
	plain := make([]byte, 4096)
	for i := range plain {
		plain[i] = byte(i*7 + 1)
	}
	const payloadOff = int64(8 * 4096)
	if _, err := dev.WriteAt(plain, payloadOff); err != nil {
		dev.Close()
		f.Close()
		t.Fatalf("写载荷失败：%v", err)
	}
	dev.Close()
	f.Close()

	raw, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := fde.OpenFrom(&testRW{f: raw}, []byte("错误口令")); err == nil {
		t.Fatal("错误口令不应解锁成功")
	}
	dec, err := fde.OpenFrom(&testRW{f: raw}, []byte("pw-123456"))
	if err != nil {
		t.Fatalf("正确口令应能解锁：%v", err)
	}
	got := make([]byte, 4096)
	if _, err := dec.ReadAt(got, payloadOff); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("解密读取失败：%v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatal("解密结果与写入的明文不一致")
	}

	// 拼接视图：块 0 走明文（NXSB），载荷块走解密
	s := &splicedReader{raw: raw, dec: dec, plainBlocks: 1}
	b0 := make([]byte, 36)
	if _, err := s.ReadAt(b0, 0); err != nil {
		t.Fatalf("读块 0 失败：%v", err)
	}
	if string(b0[32:36]) != "NXSB" {
		t.Fatalf("块 0 应能直接读到明文 NXSB，得到 %q", b0[32:36])
	}
	got2 := make([]byte, 4096)
	if _, err := s.ReadAt(got2, payloadOff); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("拼接视图读载荷失败：%v", err)
	}
	if !bytes.Equal(got2, plain) {
		t.Fatal("拼接视图读出的载荷不正确")
	}
}
