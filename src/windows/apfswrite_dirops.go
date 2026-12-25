package main

// 目录与改名：--write-mkdir / --write-rename。
//
// 这两件事都要动多类记录（目录项、inode、父目录子项数、卷超级块计数），
// 但都不分配数据块，所以没有 extent、没有 extentref、没有位图改动，比写文件干净。

import (
	"bytes"
	"fmt"
	"time"
)

// wInodeValDir 造一个目录 inode 的值。
// 与文件不同：目录没有数据流，所以不带 DSTREAM 扩展字段；
// 偏移 56 那个联合字段对目录而言是「子项数」，新目录必须是 0（写 1 会被 apfsck 判成有 1 个子项）。
func wInodeValDir(id, parent uint64, mode uint16, name string, now uint64) ([]byte, error) {
	nb := append([]byte(name), 0)
	namePad := (len(nb) + 7) &^ 7

	xfields := make([]byte, 4)
	put16(xfields, 0, 1) // 只有 1 个扩展字段（NAME）
	put16(xfields, 2, uint16(namePad))

	f1 := make([]byte, 4)
	f1[0] = inoExtName
	f1[1] = xfDoNotCopy
	put16(f1, 2, uint16(len(nb)))
	xfields = append(xfields, f1...)

	nbuf := make([]byte, namePad)
	copy(nbuf, nb)
	xfields = append(xfields, nbuf...)

	v := make([]byte, 92+len(xfields))
	put64(v, 0, parent)
	put64(v, 8, id)
	put64(v, 16, now)
	put64(v, 24, now)
	put64(v, 32, now)
	put64(v, 40, now)
	put64(v, 48, inodeNoRsrc)
	put32(v, 56, 0) // 目录：子项数 = 0
	put16(v, 80, mode)
	copy(v[92:], xfields)
	return v, nil
}

// setInodeName 把 inode 值里的 NAME 扩展字段换成新名字，其余字节原样保留。
// 改名时 inode 号、大小、数据流都不能动，所以不能重建整个 inode，只能改名字这一段。
func setInodeName(v []byte, name string) ([]byte, error) {
	if len(v) < 92 {
		return nil, fmt.Errorf("inode 记录太短")
	}
	raw := v[92:]
	if len(raw) < 4 {
		return nil, fmt.Errorf("inode 缺少扩展字段区")
	}
	num := int(le16(raw, 0))
	used := int(le16(raw, 2))
	if num > 64 || used < 0 {
		return nil, fmt.Errorf("inode 扩展字段数量异常（%d）", num)
	}
	dataStart := 4 + num*4
	if dataStart+used > len(raw) {
		return nil, fmt.Errorf("inode 扩展字段区越界")
	}

	type xf struct {
		typ, flags byte
		data       []byte
	}
	fields := make([]xf, 0, num+1)
	pos := 0
	found := false
	for i := 0; i < num; i++ {
		h := 4 + i*4
		sz := int(le16(raw, h+2))
		if pos+sz > used {
			return nil, fmt.Errorf("inode 扩展字段数据越界")
		}
		data := append([]byte(nil), raw[dataStart+pos:dataStart+pos+sz]...)
		pos += (sz + 7) &^ 7
		if raw[h] == inoExtName {
			data = append([]byte(name), 0)
			found = true
		}
		fields = append(fields, xf{raw[h], raw[h+1], data})
	}
	if !found {
		fields = append(fields, xf{inoExtName, xfDoNotCopy, append([]byte(name), 0)})
	}

	out := make([]byte, 4)
	put16(out, 0, uint16(len(fields)))
	total := 0
	for _, f := range fields {
		h := make([]byte, 4)
		h[0], h[1] = f.typ, f.flags
		put16(h, 2, uint16(len(f.data)))
		out = append(out, h...)
		total += (len(f.data) + 7) &^ 7
	}
	put16(out, 2, uint16(total))
	for _, f := range fields {
		buf := make([]byte, (len(f.data)+7)&^7)
		copy(buf, f.data)
		out = append(out, buf...)
	}

	res := make([]byte, 92+len(out))
	copy(res, v[:92])
	copy(res[92:], out)
	return res, nil
}

// Mkdir 在卷内新建一个空目录。
func (w *wEngine) Mkdir(path string) error {
	if err := w.checkWritable(); err != nil {
		return err
	}
	dirID, name, err := w.parentDir(path)
	if err != nil {
		return err
	}
	dirKey, err := w.drecKey(dirID, name)
	if err != nil {
		return err
	}
	if _, exists, err := w.catGet(dirKey); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("目标已存在：%s", name)
	}

	now := uint64(time.Now().UnixNano())
	vsb := w.vsbRaw
	id := le64(vsb, 0xb0) // apfs_next_obj_id
	if id < 16 {
		return fmt.Errorf("卷的下一个对象号异常（%d）", id)
	}
	mode := uint16(0x4000 | 0o755) // 目录 + rwxr-xr-x
	iv, err := wInodeValDir(id, dirID, mode, name, now)
	if err != nil {
		return err
	}
	if err := w.catInsert(wKeyHeader(id, recTypeInode), iv); err != nil {
		return fmt.Errorf("写目录 inode 失败：%w", err)
	}
	if err := w.catInsert(dirKey, wDrecVal(id, mode, now)); err != nil {
		return fmt.Errorf("写目录项失败：%w", err)
	}
	if err := w.bumpDirInode(dirID, 1, now); err != nil {
		return err
	}
	put64(vsb, 0xb0, id+1)              // next_obj_id
	put64(vsb, 0xc0, le64(vsb, 0xc0)+1) // num_directories（apfsck 严格比对）
	put64(vsb, 0x100, now)              // last_mod_time
	return nil
}

// checkNotInside 确认 newDir 不是 dirID 自己或它的子孙，防止把目录移进自己下面。
func (w *wEngine) checkNotInside(dirID, newDir uint64) error {
	cur := newDir
	for i := 0; i < 64; i++ {
		if cur == dirID {
			return fmt.Errorf("不能把一个目录移动/改名到它自己或它的子目录里")
		}
		if cur == 2 { // 根目录的父还是自己，到头了
			return nil
		}
		inode, ok, err := w.catGet(wKeyHeader(cur, recTypeInode))
		if err != nil {
			return err
		}
		if !ok || len(inode) < 16 {
			return fmt.Errorf("目录链上的 inode 记录缺失（%d）", cur)
		}
		parent := le64(inode, 0)
		if parent == cur {
			return nil
		}
		cur = parent
	}
	return fmt.Errorf("目录层级过深，拒绝继续")
}

// Rename 把 oldPath 改名成 newPath（同一父目录改名或跨目录移动都算）。
func (w *wEngine) Rename(oldPath, newPath string) error {
	if err := w.checkWritable(); err != nil {
		return err
	}
	oldDir, oldName, err := w.parentDir(oldPath)
	if err != nil {
		return fmt.Errorf("源路径有问题：%w", err)
	}
	oldKey, err := w.drecKey(oldDir, oldName)
	if err != nil {
		return err
	}
	oldVal, ok, err := w.catGet(oldKey)
	if err != nil {
		return err
	}
	if !ok || len(oldVal) < 18 {
		return fmt.Errorf("源文件不存在：%s", oldName)
	}

	newDir, newName, err := w.parentDir(newPath)
	if err != nil {
		return fmt.Errorf("目标路径有问题：%w", err)
	}
	newKey, err := w.drecKey(newDir, newName)
	if err != nil {
		return err
	}
	if bytes.Equal(newKey, oldKey) {
		return fmt.Errorf("新旧路径相同，不用改")
	}
	if _, exists, err := w.catGet(newKey); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("目标已存在：%s", newName)
	}

	id := le64(oldVal, 0)
	inode, ok, err := w.catGet(wKeyHeader(id, recTypeInode))
	if err != nil {
		return err
	}
	if !ok || len(inode) < 92 {
		return fmt.Errorf("源文件的 inode 记录缺失（%d）", id)
	}
	if le16(inode, 80)&0xf000 == 0x4000 {
		if err := w.checkNotInside(id, newDir); err != nil {
			return err
		}
	}

	now := uint64(time.Now().UnixNano())
	newVal := append([]byte(nil), oldVal...) // file_id / date_added / 类型位都保持不变
	if err := w.catDelete(oldKey); err != nil {
		return fmt.Errorf("删旧目录项失败：%w", err)
	}
	if err := w.catInsert(newKey, newVal); err != nil {
		return fmt.Errorf("写新目录项失败：%w", err)
	}

	updated, err := setInodeName(inode, newName)
	if err != nil {
		return err
	}
	put64(updated, 0, newDir) // parent_id
	put64(updated, 24, now)   // mod_time
	put64(updated, 32, now)   // change_time
	if err := w.catUpdate(wKeyHeader(id, recTypeInode), updated); err != nil {
		return fmt.Errorf("改 inode 失败：%w", err)
	}

	if newDir != oldDir {
		if err := w.bumpDirInode(oldDir, -1, now); err != nil {
			return err
		}
		if err := w.bumpDirInode(newDir, 1, now); err != nil {
			return err
		}
	}
	put64(w.vsbRaw, 0x100, now)
	return nil
}

// deleteDir 删一个空目录（目录项 + inode + 卷的目录计数）。
func (w *wEngine) deleteDir(dirKey []byte, now uint64) error {
	drecVal, ok, err := w.catGet(dirKey)
	if err != nil {
		return err
	}
	if !ok || len(drecVal) < 18 {
		return fmt.Errorf("目录项不存在")
	}
	id := le64(drecVal, 0)
	inode, ok, err := w.catGet(wKeyHeader(id, recTypeInode))
	if err != nil {
		return err
	}
	if !ok || len(inode) < 92 {
		return fmt.Errorf("inode 记录缺失（%d）", id)
	}
	if le16(inode, 80)&0xf000 != 0x4000 {
		return fmt.Errorf("不是目录")
	}
	if le32(inode, 56) != 0 {
		return fmt.Errorf("目录非空（%d 个子项），先删里面的东西", le32(inode, 56))
	}
	if err := w.catDelete(wKeyHeader(id, recTypeInode)); err != nil {
		return err
	}
	if err := w.catDelete(dirKey); err != nil {
		return err
	}
	vsb := w.vsbRaw
	put64(vsb, 0xc0, le64(vsb, 0xc0)-1)
	put64(vsb, 0x100, now)
	return nil
}
