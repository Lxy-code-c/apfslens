//go:build windows

package main

// 图形界面里的「真写入」：在卷里新建文件/覆盖成任意大小/新建目录/改名/删除。
//
// 命令行版是 --write-put / --write-mkdir / --write-rename / --write-del，
// 这里把同一套引擎接到 RPC 上给界面用。流程固定为：
//   关掉同一块盘的只读缓存句柄 → 单独开可写句柄 → 解析容器/卷 →
//   引擎跑操作（改动先落在内存日志里）→ commit（递增检查点）→ Sync 落盘 →
//   清掉只读缓存（界面重新打开时能看到新内容）。
// 任何一步失败都不留半个改动：引擎 commit 之前失败，盘上什么都没写。

import (
	"fmt"
	"os"
	"path"
	"strings"
)

// 界面里一次写入的数据量上限：整份数据放在内存里，太大就把 GUI 拖死。
const guiPutMaxBytes = 512 << 20

// withWriteEngine 打开可写句柄并把引擎交给 fn。fn 返回 nil 才提交。
func withWriteEngine(dev string, offset int64, oid uint64, fn func(w *wEngine, v *apfsVolume) (map[string]any, error)) (map[string]any, error) {
	// 同一块盘不能同时挂只读句柄和写句柄：先关掉缓存里那份。
	// apfsGlobalMu 与 withAPFS 同一把锁，保证不会有人在中途插进来读。
	apfsGlobalMu.Lock()
	defer apfsGlobalMu.Unlock()
	dropAPFSHandle(dev, offset)

	d, err := openWinDeviceRW(dev, offset, 0)
	if err != nil {
		return nil, fmt.Errorf("打开可写句柄失败（打物理磁盘需要管理员权限）：%v%s", err, hintForErr(err))
	}
	defer d.Close()

	c, err := openContainerLocked(d, 0)
	if err != nil {
		return nil, fmt.Errorf("解析 APFS 容器失败：%v", err)
	}
	if c.bs <= 0 {
		return nil, fmt.Errorf("容器块大小异常（%d）", c.bs)
	}
	// 界面传进来的 size 是 0（表示整块设备），这里按 NXSB 的块数补齐，
	// 否则引擎拿到的容器尺寸为 0，会以为没有空间可分配。
	if c.size <= 0 {
		c.size = int64(c.blockCnt) * int64(c.bs)
	}
	if c.size <= 0 {
		return nil, fmt.Errorf("容器尺寸未知，拒绝写入")
	}
	v, err := findVolume(c, oid)
	if err != nil {
		return nil, err
	}

	w, err := openWEngine(openWDev(d, 0, int(c.bs)), c, v)
	if err != nil {
		return nil, fmt.Errorf("准备写入失败：%v", err)
	}
	out, err := fn(w, v)
	if err != nil {
		// 还没 commit，内存里的改动直接丢弃，盘上没有任何变化。
		return nil, err
	}
	if err := w.commit(); err != nil {
		return nil, fmt.Errorf("提交失败（引擎已回滚，盘上无改动）：%v", err)
	}
	if err := d.Sync(); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	out["volume"] = v.Name
	out["xid"] = w.xid
	out["new_blocks"] = w.allocCount
	out["warnings"] = w.warnings
	// 写句柄马上关，关完让界面重新以只读方式打开，看到的就是提交后的状态。
	return out, nil
}

// cleanAPFSPath 把界面传来的路径规整成卷内绝对路径。
func cleanAPFSPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	p = strings.ReplaceAll(p, "\\", "/")
	if p == "" {
		return "", fmt.Errorf("卷内路径为空")
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if strings.Contains(p, "//") {
		p = path.Clean(p)
	}
	if p == "/" {
		return "", fmt.Errorf("不能对卷根目录做这个操作")
	}
	if strings.Contains(p, "\x00") {
		return "", fmt.Errorf("路径里有非法字符")
	}
	return p, nil
}

// statAfter 写完再以只读方式打开同一个卷核对结果，拿不到就返回 nil（不当作失败）。
func statAfter(dev string, offset int64, oid uint64, apfsPath string) *apfsStat {
	var st *apfsStat
	err := withAPFS(dev, offset, 0, oid, func(c *apfsContainer) error {
		v, err := findVolume(c, oid)
		if err != nil {
			return err
		}
		s, err := v.stat(apfsPath, 0)
		if err != nil {
			return err
		}
		st = s
		return nil
	})
	if err != nil {
		return nil
	}
	return st
}

// apiApfsMkdir 在卷里新建一个目录。
func apiApfsMkdir(dev, offStr, oidStr, apfsPath string) string {
	defer logCall("apiApfsMkdir")()
	off := int64(pUint(offStr))
	oid := pUint(oidStr)
	p, err := cleanAPFSPath(apfsPath)
	if err != nil {
		return jerr(err)
	}
	out, err := withWriteEngine(dev, off, oid, func(w *wEngine, v *apfsVolume) (map[string]any, error) {
		if err := w.Mkdir(p); err != nil {
			return nil, err
		}
		return map[string]any{"path": p}, nil
	})
	if err != nil {
		return jerr(err)
	}
	res := map[string]any{"path": p, "volume": out["volume"], "xid": out["xid"], "warnings": out["warnings"]}
	if st := statAfter(dev, off, oid, p); st != nil {
		res["verified"] = true
		res["type"] = st.Type
	} else {
		res["verified"] = false
	}
	return jok(res)
}

// apiApfsRename 改名或移动到同卷的另一个目录。
func apiApfsRename(dev, offStr, oidStr, oldPath, newPath string) string {
	defer logCall("apiApfsRename")()
	off := int64(pUint(offStr))
	oid := pUint(oidStr)
	op, err := cleanAPFSPath(oldPath)
	if err != nil {
		return jerr(err)
	}
	np, err := cleanAPFSPath(newPath)
	if err != nil {
		return jerr(err)
	}
	if op == np {
		return jerr("新旧路径相同，没有可改的地方")
	}
	out, err := withWriteEngine(dev, off, oid, func(w *wEngine, v *apfsVolume) (map[string]any, error) {
		if err := w.Rename(op, np); err != nil {
			return nil, err
		}
		return map[string]any{"from": op, "to": np}, nil
	})
	if err != nil {
		return jerr(err)
	}
	res := map[string]any{"from": op, "to": np, "volume": out["volume"], "xid": out["xid"], "warnings": out["warnings"]}
	res["verified"] = statAfter(dev, off, oid, np) != nil
	return jok(res)
}

// apiApfsDelete 删除一个文件，或删除一个空目录（非空会明确报错）。
func apiApfsDelete(dev, offStr, oidStr, apfsPath string) string {
	defer logCall("apiApfsDelete")()
	off := int64(pUint(offStr))
	oid := pUint(oidStr)
	p, err := cleanAPFSPath(apfsPath)
	if err != nil {
		return jerr(err)
	}
	out, err := withWriteEngine(dev, off, oid, func(w *wEngine, v *apfsVolume) (map[string]any, error) {
		if err := w.DeletePath(p); err != nil {
			return nil, err
		}
		return map[string]any{"path": p}, nil
	})
	if err != nil {
		return jerr(err)
	}
	res := map[string]any{"path": p, "volume": out["volume"], "xid": out["xid"], "warnings": out["warnings"]}
	res["verified"] = statAfter(dev, off, oid, p) == nil // 查得到说明没删掉
	return jok(res)
}

// apiApfsPutFile 用本地文件新建卷内文件；replace 非空时允许覆盖同名文件并改大小。
func apiApfsPutFile(dev, offStr, oidStr, apfsPath, localFile, replace string) string {
	defer logCall("apiApfsPutFile")()
	off := int64(pUint(offStr))
	oid := pUint(oidStr)
	p, err := cleanAPFSPath(apfsPath)
	if err != nil {
		return jerr(err)
	}
	localFile = strings.Trim(strings.TrimSpace(localFile), "\"")
	if localFile == "" {
		return jerr("还没有选择本地文件")
	}
	fi, err := os.Stat(localFile)
	if err != nil {
		return jerr(fmt.Sprintf("看不到这个文件：%v", err))
	}
	if fi.IsDir() {
		return jerr("选中的是目录；要建目录请用「新建文件夹」")
	}
	if fi.Size() > guiPutMaxBytes {
		return jerr(fmt.Sprintf("文件太大（%.1f MB），界面写入上限 %d MB；请用命令行 --write-put",
			float64(fi.Size())/(1<<20), guiPutMaxBytes>>20))
	}
	data, err := os.ReadFile(localFile)
	if err != nil {
		return jerr(fmt.Sprintf("读本地文件失败：%v", err))
	}
	doReplace := strings.TrimSpace(replace) == "1" || strings.EqualFold(strings.TrimSpace(replace), "true")
	out, err := withWriteEngine(dev, off, oid, func(w *wEngine, v *apfsVolume) (map[string]any, error) {
		if err := w.PutFile(p, data, doReplace); err != nil {
			return nil, err
		}
		return map[string]any{"path": p}, nil
	})
	if err != nil {
		return jerr(err)
	}
	res := map[string]any{
		"path": p, "bytes": len(data), "replace": doReplace,
		"volume": out["volume"], "xid": out["xid"], "warnings": out["warnings"],
		"local_file": localFile,
	}
	// 回读校验：重新只读解析，尺寸必须和本地文件一致。
	if st := statAfter(dev, off, oid, p); st != nil {
		res["verified"] = st.Size == uint64(len(data))
		res["size_on_disk"] = st.Size
	} else {
		res["verified"] = false
	}
	return jok(res)
}

// apiPickPutFile 选一个本地文件（新建/覆盖用），同时返回文件名，界面可以拿它当默认卷内名。
func apiPickPutFile() string {
	script := `Add-Type -AssemblyName System.Windows.Forms | Out-Null
$d = New-Object System.Windows.Forms.OpenFileDialog
$d.Title = "选择要写入 APFS 卷的本地文件"
$d.Filter = "所有文件|*.*"
$d.CheckFileExists = $true
if ($d.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) { $d.FileName }`
	out, err := runPS(script)
	if err != nil {
		return jerr(fmt.Sprintf("打开文件对话框失败：%v", err))
	}
	p := strings.TrimSpace(os.ExpandEnv(out))
	if p == "" {
		return jerr("没有选择文件")
	}
	fi, err := os.Stat(p)
	if err != nil {
		return jerr(fmt.Sprintf("看不到这个文件：%v", err))
	}
	return jok(map[string]any{"path": p, "name": fi.Name(), "size": fi.Size()})
}
