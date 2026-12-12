package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
)

// 写回是破坏性操作，所以入口只有命令行这一个，而且要显式写出目标路径：
//
//	apfslens --write-back <镜像|设备> <分区偏移> "<卷内路径>" <你手上的同名文件> [--password 密码]
//
// 图形界面里没有这个按钮：一个误点就能改掉别人的照片，不值得。
func cliWriteBack(args []string) int {
	if len(args) < 4 {
		fmt.Fprintln(os.Stderr, "用法：--write-back <镜像/设备> <分区偏移（裸镜像填 0）> <卷内路径> <本地文件> [--password 密码]")
		return 2
	}
	dev := args[0]
	off, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil || off < 0 {
		fmt.Fprintln(os.Stderr, "分区偏移必须是非负整数（裸 APFS 镜像填 0）")
		return 2
	}
	apfsPath := args[2]
	local := args[3]
	pass := ""
	for i := 4; i+1 < len(args); i++ {
		if args[i] == "--password" {
			pass = args[i+1]
		}
	}

	if pass != "" {
		fmt.Fprintln(os.Stderr, "加密卷不支持原地写回（数据块是密文）")
		return 1
	}
	localData, err := os.ReadFile(local)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读本地文件失败：%v\n", err)
		return 1
	}

	// 直接开可写句柄：写回必须是真实写入，不能用只读打开的缓存容器。
	f, err := os.OpenFile(dev, os.O_RDWR, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开 %s 失败：%v（写回需要可写权限；镜像文件请去掉只读属性）\n", dev, err)
		return 1
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		fmt.Fprintf(os.Stderr, "取大小失败：%v\n", err)
		return 1
	}
	size := fi.Size()
	if !fi.Mode().IsRegular() {
		size = deviceSize(f, 0)
	}
	if size <= 0 {
		fmt.Fprintln(os.Stderr, "无法确定容器大小")
		return 1
	}

	c, err := openAPFSContainer(io.NewSectionReader(f, off, size), size)
	if err != nil {
		fmt.Fprintf(os.Stderr, "解析 APFS 失败：%v\n", err)
		return 1
	}
	if len(c.volumes) == 0 {
		fmt.Fprintln(os.Stderr, "这个容器里没有可用的 APFS 卷")
		return 1
	}
	// 卷内路径可能要先经过卷枚举：找第一个能 stat 到它的卷
	var v *apfsVolume
	for _, cand := range c.volumes {
		if _, err := cand.stat(apfsPath, 0); err == nil {
			v = cand
			break
		}
	}
	if v == nil {
		fmt.Fprintf(os.Stderr, "卷内找不到 %s\n", apfsPath)
		return 1
	}
	plan, err := v.planWriteBack(apfsPath, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "拒绝写回：%v\n", err)
		return 1
	}
	if int64(len(localData)) != plan.Size {
		fmt.Fprintf(os.Stderr, "尺寸不符：卷内 %s 是 %d 字节，本地文件 %d 字节。\n原地写回只能覆盖等尺寸内容，不能改大小\n",
			apfsPath, plan.Size, len(localData))
		return 1
	}
	backup, err := plan.Original(c.r)
	if err != nil {
		fmt.Fprintf(os.Stderr, "备份原内容失败：%v\n", err)
		return 1
	}
	bakPath := local + ".apfslens-orig"
	if err := os.WriteFile(bakPath, backup, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "写备份文件 %s 失败：%v\n", bakPath, err)
		return 1
	}
	fmt.Printf("卷 %q · %s · %d 字节 · %d 个数据块\n原内容已备份到 %s\n",
		v.Name, apfsPath, plan.Size, len(plan.Extents), bakPath)
	if err := plan.Overwrite(&offsetWriter{f: f, base: off}, localData); err != nil {
		fmt.Fprintf(os.Stderr, "写回失败：%v\n原内容备份仍在 %s，可用 --write-back 把 %s 写回去\n", err, bakPath, bakPath)
		return 1
	}
	if err := f.Sync(); err != nil {
		fmt.Fprintf(os.Stderr, "落盘失败：%v\n", err)
		return 1
	}
	fmt.Printf("已写回 %d 字节，逐段回读校验通过。\n", plan.Size)
	return 0
}
