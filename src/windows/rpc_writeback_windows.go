//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 写回：把本地一份「同尺寸」文件覆盖到卷内文件已经占用的数据块上。
// 破坏性操作，所以整个流程是：选文件 → 核对尺寸 → 落备份 → 写 → 逐段回读。
// 任何一步失败都停下，备份文件留在本地，可以再用同一条路径把备份写回去。

func apiPickWriteFile() string {
	// 用系统文件对话框而不是网页的 <input type=file>：一是能拿到真实路径（写回要按路径读，
	// 不把整个文件塞进 JS 内存），二是用户能一眼看到自己在选什么。
	script := `Add-Type -AssemblyName System.Windows.Forms | Out-Null
$d = New-Object System.Windows.Forms.OpenFileDialog
$d.Title = "选择要写回的本地文件（必须与卷内文件同尺寸）"
$d.Filter = "所有文件|*.*"
$d.CheckFileExists = $true
if ($d.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) { $d.FileName }`
	out, err := runPS(script)
	if err != nil {
		return jerr(fmt.Sprintf("打开文件对话框失败：%v", err))
	}
	p := strings.TrimSpace(out)
	if p == "" {
		return jerr("没有选择文件")
	}
	fi, err := os.Stat(p)
	if err != nil {
		return jerr(fmt.Sprintf("看不到这个文件：%v", err))
	}
	return jok(map[string]any{"path": p, "size": fi.Size()})
}

func volumeStat(dev string, offset, oid uint64, apfsPath, snap string) (*apfsStat, error) {
	var st *apfsStat
	err := withAPFS(dev, int64(offset), 0, oid, func(c *apfsContainer) error {
		v, err := findVolume(c, oid)
		if err != nil {
			return err
		}
		s2, err := v.stat(apfsPath, parseSnap(snap))
		if err != nil {
			return err
		}
		st = s2
		return nil
	})
	return st, err
}

// apiApfsStat 给界面用：写回前先核对卷内文件大小，避免用户在尺寸不一致时还去点确认。
func apiApfsStat(dev, offStr, oidStr, apfsPath, snap string) string {
	st, err := volumeStat(dev, pUint(offStr), pUint(oidStr), apfsPath, snap)
	if err != nil {
		return jerr(err)
	}
	return jok(map[string]any{"size": st.Size, "type": st.Type, "flag": st.Flag, "nlink": st.Nlink})
}

func apiWriteBack(dev, offStr, oidStr, apfsPath, localFile string) string {
	defer logCall("apiWriteBack")()
	off := pUint(offStr)
	oid := pUint(oidStr)
	apfsPath = strings.TrimSpace(apfsPath)
	if apfsPath == "" || !strings.HasPrefix(apfsPath, "/") {
		apfsPath = "/" + strings.TrimPrefix(apfsPath, "/")
	}
	if apfsPath == "" {
		return jerr("卷内路径为空")
	}
	localFile = strings.Trim(strings.TrimSpace(localFile), "\"")
	if localFile == "" {
		return jerr("还没有选择本地文件")
	}
	fi, err := os.Stat(localFile)
	if err != nil {
		return jerr(fmt.Sprintf("读本地文件失败：%v", err))
	}
	if fi.IsDir() {
		return jerr("选中的是目录，写回需要单个文件")
	}
	data, err := os.ReadFile(localFile)
	if err != nil {
		return jerr(fmt.Sprintf("读本地文件失败：%v", err))
	}

	var plan *writePlan
	var volName string
	var backup []byte
	err = withAPFS(dev, int64(off), 0, oid, func(c *apfsContainer) error {
		v, err := findVolume(c, oid)
		if err != nil {
			return err
		}
		volName = v.Name
		p, err := v.planWriteBack(apfsPath, 0)
		if err != nil {
			return err
		}
		if int64(len(data)) != p.Size {
			return fmt.Errorf("尺寸不符：卷内 %s 是 %d 字节，本地文件 %d 字节；原地写回不能改大小",
				apfsPath, p.Size, len(data))
		}
		b, err := p.Original(c.r)
		if err != nil {
			return fmt.Errorf("读原内容做备份失败（已放弃写入）：%v", err)
		}
		backup = b
		plan = p
		return nil
	})
	if err != nil {
		return jerr(err.Error())
	}
	if plan == nil {
		return jerr("没有可写的数据块")
	}

	bakPath := localFile + ".apfslens-orig"
	if err := os.WriteFile(bakPath, backup, 0o600); err != nil {
		return jerr(fmt.Sprintf("备份原内容到 %s 失败，已放弃写入：%v", bakPath, err))
	}

	// 写句柄单独开：容器缓存里那份是只读打开的，也绝不该被复用成写通道。
	drw, err := openWinDeviceRW(dev, int64(off), 0)
	if err != nil {
		return jerr(fmt.Sprintf("打开可写句柄失败（可能需要管理员权限）：%v", err))
	}
	defer drw.Close()

	if err := plan.Overwrite(drw, data); err != nil {
		return jerr(fmt.Sprintf("%v\n原内容已备份在 %s，可用「回滚」把它写回去", err, bakPath))
	}

	// 写完把容器缓存丢掉：它里面还缓存着旧的数据块，不清掉的话界面会继续显示旧内容。
	dropAPFSHandle(dev, int64(off))
	return jok(map[string]any{
		"volume":    volName,
		"path":      apfsPath,
		"bytes":     plan.Size,
		"blocks":    len(plan.Extents),
		"backup":    bakPath,
		"local_file": localFile,
	})
}

// apiWriteBackRollback 把 <本地文件>.apfslens-orig 写回卷内，用来撤销上一次写回。
func apiWriteBackRollback(dev, offStr, oidStr, apfsPath, localFile string) string {
	return apiWriteBack(dev, offStr, oidStr, apfsPath, filepath.Clean(localFile)+".apfslens-orig")
}
