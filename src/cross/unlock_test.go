package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	fde "github.com/go-fde/apfs"
)

// 造一块「FileVault 形状」的盘：go-fde Format 写 NXSB 与 keybag，
// 之后经 Device 写下去的字节是 AES-XTS 密文。用它验证解锁链路：
// 密钥推导 → keybag → VEK → XTS 解密 → 明文/密文分块拼接。
func buildEncrypted(t *testing.T, dir string, pass []byte, payload []byte) string {
	t.Helper()
	p := filepath.Join(dir, "fv.img")
	if err := os.WriteFile(p, make([]byte, 64<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	dev, err := fde.Format(p, pass)
	if err != nil {
		t.Fatalf("format: %v", err)
	}
	if _, err := dev.WriteAt(payload, 8192); err != nil {
		dev.Close()
		t.Fatalf("write payload: %v", err)
	}
	dev.Close()
	return p
}

func TestUnlockRoundTrip(t *testing.T) {
	dir := t.TempDir()
	pass := []byte("correct horse battery staple")
	payload := bytes.Repeat([]byte("APFSLENS-SECRET-BLOCK."), 4096/len("APFSLENS-SECRET-BLOCK.")+1)[:4096]
	_ = payload

	img := buildEncrypted(t, dir, pass, bytes.Repeat([]byte{0xAB}, 4096))

	f, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	dec, err := fde.OpenFrom(roDevice{f: f}, pass)
	if err != nil {
		t.Fatalf("正确密码应当解开：%v", err)
	}
	// 经解锁层读回来必须是明文
	got := make([]byte, 4096)
	if _, err := dec.ReadAt(got, 8192); err != nil {
		t.Fatalf("read: %v", err)
	}
	for i, b := range got {
		if b != 0xAB {
			t.Fatalf("第 %d 字节应解密为 0xAB，得到 %#x", i, b)
		}
	}
	// 直接读盘拿到的必须是密文（确认真的加密过）
	if raw := make([]byte, 4096); true {
		if _, err := f.ReadAt(raw, 8192); err != nil {
			t.Fatalf("raw read: %v", err)
		}
		if bytes.Equal(raw, got) {
			t.Fatal("盘上是明文，测试没有真正覆盖加密路径")
		}
	}
}

func TestUnlockWrongPassword(t *testing.T) {
	dir := t.TempDir()
	img := buildEncrypted(t, dir, []byte("right-pass"), make([]byte, 4096))
	f, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := unlockContainer(f, 1<<20, "wrong-pass"); err == nil {
		t.Fatal("错误密码不应解开")
	}
}

// 分块拼接：块 0 走原盘（明文），其余走解密层，且跨块边界不能错位。
func TestSplicedReaderBoundaries(t *testing.T) {
	dir := t.TempDir()
	img := buildEncrypted(t, dir, []byte("pw"), bytes.Repeat([]byte{0x5A}, 8192))
	f, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec, err := fde.OpenFrom(roDevice{f: f}, []byte("pw"))
	if err != nil {
		t.Fatal(err)
	}
	sp := &splicedReader{raw: f, dec: dec, plainBlocks: 1}

	// 块 0 的任意偏移（且不跨块）都必须等于原盘字节：FileVault 的 NXSB 是明文
	for _, off := range []int64{0, 100, 4088} {
		a := make([]byte, 8)
		b := make([]byte, 8)
		if _, err := sp.ReadAt(a, off); err != nil {
			t.Fatal(err)
		}
		if _, err := f.ReadAt(b, off); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(a, b) {
			t.Fatalf("偏移 %d：块 0 应保持原盘字节", off)
		}
	}
	// 跨块边界：payload 写在偏移 8192（块 2），所以从 8184 起的后半段
	// 必须是解密后的 0x5A —— 这条能抓住「只对齐到块内偏移、没整块读」的错。
	span := make([]byte, 16)
	if _, err := sp.ReadAt(span, 8184); err != nil {
		t.Fatal(err)
	}
	for i := 8; i < 16; i++ {
		if span[i] != 0x5A {
			t.Fatalf("跨块读到 %#x（第 %d 字节，偏移 8184 起），应为解密后的 0x5A", span[i], i)
		}
	}
}
