package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
)

// 需要一块真实的 APFS 镜像才能跑（默认跳过）：
//
//	APFS_IMG=/tmp/apfsimg/test.img go test -run WriteBack -v .
//
// 测试只在镜像副本上写，原图不动。
func openImg(t *testing.T, path string) (*os.File, *apfsContainer) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	c, err := openAPFSContainer(f, fi.Size())
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	return f, c
}

func firstFile(t *testing.T, v *apfsVolume) string {
	t.Helper()
	ents, err := v.listDir("/", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if e.Type == "file" {
			return "/" + e.Name
		}
	}
	t.Fatal("镜像里没有普通文件")
	return ""
}

func TestWriteBackOverwrite(t *testing.T) {
	src := os.Getenv("APFS_IMG")
	if src == "" {
		t.Skip("设置 APFS_IMG 指向 APFS 镜像后运行")
	}
	dst := "/tmp/apfslens-wb-test.img"
	in, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, in, 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dst)

	f, c := openImg(t, dst)
	defer f.Close()
	v := c.volumes[0]
	path := firstFile(t, v)

	plan, err := v.planWriteBack(path, 0)
	if err != nil {
		t.Fatalf("规划写回失败：%v", err)
	}
	orig, err := plan.Original(c.r)
	if err != nil {
		t.Fatalf("读原内容失败：%v", err)
	}
	newData := make([]byte, plan.Size)
	for i := range newData {
		newData[i] = byte('A' + i%26)
	}
	var before bytes.Buffer
	if _, err := v.readFile(path, 0, &before); err != nil {
		t.Fatalf("读原内容失败：%v", err)
	}
	if !bytes.Equal(orig, before.Bytes()) {
		t.Fatalf("备份内容与文件真实内容不一致：备份长度 %d（sha=%x），真实 %d（sha=%x）——备份会把盘写坏",
			len(orig), sha256.Sum256(orig), before.Len(), sha256.Sum256(before.Bytes()))
	}
	if bytes.Equal(orig, newData) {
		t.Fatal("新内容与原内容相同，测不出效果")
	}
	if err := plan.Overwrite(f, newData); err != nil {
		t.Fatalf("写回失败：%v", err)
	}
	f.Sync()
	f.Close()

	// 重新打开镜像，确认读出来的是新内容，且块布局没变
	f2, c2 := openImg(t, dst)
	defer f2.Close()
	v2 := c2.volumes[0]
	var out bytes.Buffer
	n, err := v2.readFile(path, 0, &out)
	if err != nil {
		t.Fatalf("写回后读取失败（容器结构被破坏了？）：%v", err)
	}
	if n != plan.Size || !bytes.Equal(out.Bytes(), newData) {
		t.Fatalf("写回后内容不一致：读到 %d 字节，期望 %d；sha=%x/%x",
			n, plan.Size, sha256.Sum256(out.Bytes()), sha256.Sum256(newData))
	}
	plan2, err := v2.planWriteBack(path, 0)
	if err != nil {
		t.Fatalf("写回后无法再次规划（元数据异常）：%v", err)
	}
	if len(plan2.Extents) != len(plan.Extents) || plan2.Size != plan.Size {
		t.Fatalf("写回改变了块布局：%+v → %+v", plan.Extents, plan2.Extents)
	}

	// 再写回原内容，确认能反复写（不是一次性）
	plan3, err := v2.planWriteBack(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan3.Overwrite(f2, orig); err != nil {
		t.Fatalf("回滚写失败：%v", err)
	}
	f2.Sync()
	f2.Close()
	f3, c3 := openImg(t, dst)
	defer f3.Close()
	var back bytes.Buffer
	if _, err := c3.volumes[0].readFile(path, 0, &back); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(back.Bytes(), orig) {
		t.Fatal("回滚后内容与原始不一致")
	}
}

func TestWriteBackSizeMismatch(t *testing.T) {
	src := os.Getenv("APFS_IMG")
	if src == "" {
		t.Skip("设置 APFS_IMG 指向 APFS 镜像后运行")
	}
	f, c := openImg(t, src)
	defer f.Close()
	v := c.volumes[0]
	plan, err := v.planWriteBack(firstFile(t, v), 0)
	if err != nil {
		t.Fatal(err)
	}
	// 少一个字节：必须拒绝，不能靠"补零"或"截断"糊过去
	if err := plan.Overwrite(f, make([]byte, plan.Size-1)); err == nil {
		t.Fatal("尺寸不符时应该报错")
	}
}

func TestWriteBackRefusesSnapshotView(t *testing.T) {
	src := os.Getenv("APFS_IMG")
	if src == "" {
		t.Skip("设置 APFS_IMG 指向 APFS 镜像后运行")
	}
	f, c := openImg(t, src)
	defer f.Close()
	v := c.volumes[0]
	_, err := v.planWriteBack(firstFile(t, v), 12345)
	if err == nil {
		t.Fatal("快照视图应该被拒绝")
	}
	if !errors.Is(err, errWriteGuard) {
		t.Fatalf("错误类型不对：%v", err)
	}
}

func TestWriteBackRefusesDirectory(t *testing.T) {
	src := os.Getenv("APFS_IMG")
	if src == "" {
		t.Skip("设置 APFS_IMG 指向 APFS 镜像后运行")
	}
	f, c := openImg(t, src)
	defer f.Close()
	v := c.volumes[0]
	_, err := v.planWriteBack("/", 0)
	if err == nil {
		t.Fatal("目录应该被拒绝")
	}
	fmt.Println("目录拒绝原因：", err)
}

// 只读打开时（例如 Windows 的 GENERIC_READ 句柄）不该能写：
// os.Open 打开的 *os.File 调 WriteAt 会返回错误，写回必须原样报出来。
func TestWriteBackReadOnlyHandle(t *testing.T) {
	src := os.Getenv("APFS_IMG")
	if src == "" {
		t.Skip("设置 APFS_IMG 指向 APFS 镜像后运行")
	}
	ro, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	fi, _ := ro.Stat()
	c, err := openAPFSContainer(ro, fi.Size())
	if err != nil {
		t.Fatal(err)
	}
	v := c.volumes[0]
	plan, err := v.planWriteBack(firstFile(t, v), 0)
	if err != nil {
		t.Fatal(err)
	}
	err = plan.Overwrite(ro, make([]byte, plan.Size))
	if err == nil {
		t.Fatal("只读句柄上的写入应该失败")
	}
	t.Logf("只读句柄按预期拒绝：%v", err)
	_ = io.Discard
}
