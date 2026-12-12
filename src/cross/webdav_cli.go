package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"io"
	"time"
)

// 只读 WebDAV 的命令行入口，主要给 Windows 挂盘符和跨平台自测用：
//
//	apfslens --webdav <镜像/设备> <分区偏移> [--vol 卷名] [--port 0] [--token 随机]
//
// 端口落在 127.0.0.1 上，随机 token 作 Basic 密码（用户名为 apfslens）。
func cliWebDAV(args []string) int {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "用法：--webdav <镜像/设备> <分区偏移> [--vol 卷名] [--port 0]")
		return 2
	}
	dev := args[0]
	off, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil || off < 0 {
		fmt.Fprintln(os.Stderr, "分区偏移必须是非负整数")
		return 2
	}
	port := "0"
	volName := ""
	for i := 2; i+1 < len(args); i++ {
		if args[i] == "--port" {
			port = args[i+1]
		}
		if args[i] == "--vol" {
			volName = args[i+1]
		}
	}
	f, err := os.Open(dev)
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开 %s 失败：%v\n", dev, err)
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
	c, err := openAPFSContainer(io.NewSectionReader(f, off, size), size)
	if err != nil {
		fmt.Fprintf(os.Stderr, "解析 APFS 失败：%v\n", err)
		return 1
	}
	var vol *apfsVolume
	for _, v := range c.volumes {
		if volName == "" || v.Name == volName {
			vol = v
			break
		}
	}
	if vol == nil {
		fmt.Fprintln(os.Stderr, "找不到指定卷")
		return 1
	}

	tok := make([]byte, 16)
	_, _ = rand.Read(tok)
	token := hex.EncodeToString(tok)

	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "监听失败：%v\n", err)
		return 1
	}
	addr := ln.Addr().(*net.TCPAddr)
	srv := &http.Server{Handler: newDavHandler(vol, "apfslens", token), ReadHeaderTimeout: 10 * time.Second}
	fmt.Printf("卷 %q 已挂成只读 WebDAV：\n  http://127.0.0.1:%d/\n  用户名 apfslens · 密码 %s\n按 Ctrl+C 结束。\n", vol.Name, addr.Port, token)
	return serveErr(srv.Serve(ln))
}

func serveErr(err error) int {
	if err != nil {
		fmt.Fprintf(os.Stderr, "服务结束：%v\n", err)
		return 1
	}
	return 0
}

