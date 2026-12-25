package main

// 「真写入」的命令行入口。
//
//	apfslens --write-put <镜像|设备> <分区偏移> "<卷内路径>" <本地文件> [--replace] [--vol 名称]
//	apfslens --write-del <镜像|设备> <分区偏移> "<卷内路径>" [--vol 名称]
//	apfslens --write-mkdir <镜像|设备> <分区偏移> "<卷内路径>" [--vol 名称]
//	apfslens --write-rename <镜像|设备> <分区偏移> "<原路径>" "<新路径>" [--vol 名称]
//
// 和 --write-back 一样只在命令行暴露：能新建、能删文件，误操作的代价比覆盖写回更大。

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

type xTarget struct {
	f    *os.File
	off  int64
	size int64
	c    *apfsContainer
	v    *apfsVolume
}

func parseWArgs(args []string) (dev string, off int64, rest []string, volName string, replace bool, ok bool) {
	if len(args) < 3 {
		return "", 0, nil, "", false, false
	}
	dev = args[0]
	o, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil || o < 0 {
		return "", 0, nil, "", false, false
	}
	for i := 2; i < len(args); i++ {
		switch args[i] {
		case "--replace":
			replace = true
		case "--vol":
			if i+1 < len(args) {
				volName = args[i+1]
				i++
			}
		default:
			rest = append(rest, args[i])
		}
	}
	return dev, o, rest, volName, replace, true
}

// openXTarget 打开可写句柄并解析容器；volName 为空时取第一个卷。
func openXTarget(dev string, off int64, volName string) (*xTarget, error) {
	f, err := os.OpenFile(dev, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("打开 %s 失败：%w（写入需要可写权限）", dev, err)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	size := fi.Size()
	if !fi.Mode().IsRegular() {
		size = deviceSize(f, 0)
	}
	if size <= 0 {
		f.Close()
		return nil, fmt.Errorf("无法确定容器大小")
	}
	if off >= size {
		f.Close()
		return nil, fmt.Errorf("分区偏移 %d 超出文件大小 %d", off, size)
	}
	c, err := openAPFSContainer(io.NewSectionReader(f, off, size-off), size-off)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("解析 APFS 失败：%w", err)
	}
	if len(c.volumes) == 0 {
		f.Close()
		return nil, fmt.Errorf("这个容器里没有可用的 APFS 卷")
	}
	var v *apfsVolume
	if volName == "" {
		v = c.volumes[0]
	} else {
		for _, cand := range c.volumes {
			if cand.Name == volName || cand.UUID == volName {
				v = cand
				break
			}
		}
		if v == nil {
			if n, err := strconv.Atoi(volName); err == nil && n >= 0 && n < len(c.volumes) {
				v = c.volumes[n]
			}
		}
		if v == nil {
			f.Close()
			return nil, fmt.Errorf("找不到卷 %s", volName)
		}
	}
	if v.OpenErr != "" {
		f.Close()
		return nil, fmt.Errorf("卷解析失败：%s", v.OpenErr)
	}
	return &xTarget{f: f, off: off, size: size - off, c: c, v: v}, nil
}

func cliWritePut(args []string) int {
	dev, off, rest, volName, replace, ok := parseWArgs(args)
	if !ok || len(rest) < 2 {
		fmt.Fprintln(os.Stderr, "用法：--write-put <镜像/设备> <分区偏移（裸镜像填 0）> <卷内路径> <本地文件> [--replace] [--vol 卷名]")
		return 2
	}
	apfsPath, local := rest[0], rest[1]
	data, err := os.ReadFile(local)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读本地文件失败：%v\n", err)
		return 1
	}
	t, err := openXTarget(dev, off, volName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	defer t.f.Close()

	d := openWDev(t.f, t.off, int(t.c.bs))
	w, err := openWEngine(d, t.c, t.v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "准备写入失败：%v\n", err)
		return 1
	}
	for _, msg := range w.warnings {
		fmt.Fprintf(os.Stderr, "提醒：%s\n", msg)
	}
	if err := w.PutFile(apfsPath, data, replace); err != nil {
		fmt.Fprintf(os.Stderr, "写入失败（未提交，盘上没有任何改动）：%v\n", err)
		return 1
	}
	if err := w.commit(); err != nil {
		fmt.Fprintf(os.Stderr, "提交失败，正在回滚：%v\n", err)
		return 1
	}
	fmt.Printf("已写入 %s：%d 字节，%d 个数据块，新检查点 xid=%d\n", apfsPath, len(data), w.allocCount, w.xid)

	// 回读校验：重新以只读方式解析同一个镜像，把文件内容读出来比对。
	if err := t.f.Sync(); err != nil {
		fmt.Fprintf(os.Stderr, "落盘失败：%v\n", err)
		return 1
	}
	got, err := readBackFile(t.f, t.off, t.size, apfsPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "写入已完成，但回读校验失败：%v\n", err)
		return 1
	}
	if !bytes.Equal(got, data) {
		fmt.Fprintf(os.Stderr, "写入已完成，但回读内容与本地文件不一致（%d vs %d 字节）\n", len(got), len(data))
		return 1
	}
	fmt.Printf("回读校验通过：%d 字节一致\n", len(got))
	return 0
}

func cliWriteDel(args []string) int {
	dev, off, rest, volName, _, ok := parseWArgs(args)
	if !ok || len(rest) < 1 {
		fmt.Fprintln(os.Stderr, "用法：--write-del <镜像/设备> <分区偏移（裸镜像填 0）> <卷内路径> [--vol 卷名]")
		return 2
	}
	apfsPath := rest[0]
	t, err := openXTarget(dev, off, volName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	defer t.f.Close()

	d := openWDev(t.f, t.off, int(t.c.bs))
	w, err := openWEngine(d, t.c, t.v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "准备写入失败：%v\n", err)
		return 1
	}
	for _, msg := range w.warnings {
		fmt.Fprintf(os.Stderr, "提醒：%s\n", msg)
	}
	if err := w.DeletePath(apfsPath); err != nil {
		fmt.Fprintf(os.Stderr, "删除失败（未提交）：%v\n", err)
		return 1
	}
	if err := w.commit(); err != nil {
		fmt.Fprintf(os.Stderr, "提交失败，正在回滚：%v\n", err)
		return 1
	}
	fmt.Printf("已删除 %s，新检查点 xid=%d\n", apfsPath, w.xid)

	if _, err := readBackFile(t.f, t.off, t.size, apfsPath); err == nil {
		fmt.Fprintf(os.Stderr, "删除后仍能读到该文件，异常\n")
		return 1
	}
	fmt.Printf("回读确认：文件已不存在\n")
	return 0
}

func cliWriteMkdir(args []string) int {
	dev, off, rest, volName, _, ok := parseWArgs(args)
	if !ok || len(rest) < 1 {
		fmt.Fprintln(os.Stderr, "用法：--write-mkdir <镜像/设备> <分区偏移（裸镜像填 0）> <卷内路径> [--vol 卷名]")
		return 2
	}
	p := rest[0]
	t, err := openXTarget(dev, off, volName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	defer t.f.Close()

	d := openWDev(t.f, t.off, int(t.c.bs))
	w, err := openWEngine(d, t.c, t.v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "准备写入失败：%v\n", err)
		return 1
	}
	for _, msg := range w.warnings {
		fmt.Fprintf(os.Stderr, "提醒：%s\n", msg)
	}
	if err := w.Mkdir(p); err != nil {
		fmt.Fprintf(os.Stderr, "建目录失败（未提交，盘上没有任何改动）：%v\n", err)
		return 1
	}
	if err := w.commit(); err != nil {
		fmt.Fprintf(os.Stderr, "提交失败，正在回滚：%v\n", err)
		return 1
	}
	fmt.Printf("已创建目录 %s，新检查点 xid=%d\n", p, w.xid)
	if err := t.f.Sync(); err != nil {
		fmt.Fprintf(os.Stderr, "落盘失败：%v\n", err)
		return 1
	}
	c2, err := openAPFSContainer(io.NewSectionReader(t.f, t.off, t.size), t.size)
	if err != nil || len(c2.volumes) == 0 {
		fmt.Fprintf(os.Stderr, "已写入，但回读解析失败：%v\n", err)
		return 1
	}
	st, err := c2.volumes[0].stat(p, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "已写入，但回读找不到目录：%v\n", err)
		return 1
	}
	fmt.Printf("回读确认：目录存在（%s，mode=%o）\n", st.Type, st.Mode)
	return 0
}

func cliWriteRename(args []string) int {
	dev, off, rest, volName, _, ok := parseWArgs(args)
	if !ok || len(rest) < 2 {
		fmt.Fprintln(os.Stderr, "用法：--write-rename <镜像/设备> <分区偏移（裸镜像填 0）> <原路径> <新路径> [--vol 卷名]")
		return 2
	}
	oldPath, newPath := rest[0], rest[1]
	t, err := openXTarget(dev, off, volName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	defer t.f.Close()

	d := openWDev(t.f, t.off, int(t.c.bs))
	w, err := openWEngine(d, t.c, t.v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "准备写入失败：%v\n", err)
		return 1
	}
	for _, msg := range w.warnings {
		fmt.Fprintf(os.Stderr, "提醒：%s\n", msg)
	}
	if err := w.Rename(oldPath, newPath); err != nil {
		fmt.Fprintf(os.Stderr, "改名失败（未提交，盘上没有任何改动）：%v\n", err)
		return 1
	}
	if err := w.commit(); err != nil {
		fmt.Fprintf(os.Stderr, "提交失败，正在回滚：%v\n", err)
		return 1
	}
	fmt.Printf("已改名 %s → %s，新检查点 xid=%d\n", oldPath, newPath, w.xid)
	if err := t.f.Sync(); err != nil {
		fmt.Fprintf(os.Stderr, "落盘失败：%v\n", err)
		return 1
	}
	c2, err := openAPFSContainer(io.NewSectionReader(t.f, t.off, t.size), t.size)
	if err != nil || len(c2.volumes) == 0 {
		fmt.Fprintf(os.Stderr, "已写入，但回读解析失败：%v\n", err)
		return 1
	}
	if _, err := c2.volumes[0].stat(newPath, 0); err != nil {
		fmt.Fprintf(os.Stderr, "已写入，但回读找不到新路径：%v\n", err)
		return 1
	}
	if _, err := c2.volumes[0].stat(oldPath, 0); err == nil {
		fmt.Fprintf(os.Stderr, "已写入，但旧路径居然还在\n")
		return 1
	}
	fmt.Printf("回读确认：新路径存在、旧路径已消失\n")
	return 0
}

// readBackFile 用只读解析层把刚写完的镜像重新读一遍。
func readBackFile(f *os.File, off, size int64, path string) ([]byte, error) {
	c, err := openAPFSContainer(io.NewSectionReader(f, off, size), size)
	if err != nil {
		return nil, err
	}
	if len(c.volumes) == 0 {
		return nil, fmt.Errorf("重新解析后没有卷")
	}
	st, err := c.volumes[0].stat(path, 0)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if _, err := c.volumes[0].readFile(path, 0, &buf); err != nil {
		return nil, err
	}
	if uint64(buf.Len()) != st.Size {
		return nil, fmt.Errorf("读出 %d 字节，stat 说 %d 字节", buf.Len(), st.Size)
	}
	return buf.Bytes(), nil
}

var _ = strings.TrimSpace
