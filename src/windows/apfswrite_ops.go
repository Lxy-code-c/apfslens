package main

// APFS 写入引擎（第三层）：文件级操作——新建、整文件替换、删除，以及对应的
// 目录项 / inode / 数据流 / 数据块 / 物理 extent 记录编码。
//
// 只处理「普通文件」，只做「一整块新数据」或「整块删掉」，不做改名、不改权限、
// 不碰符号链接和目录树结构。

import (
	"fmt"
	"hash/crc32"
	"strings"
	"time"
)

const (
	inoExtName     = 4
	inoExtDstream  = 8
	xfDoNotCopy    = 0x02
	xfSystemField  = 0x20
	inodeNoRsrc    = 0x8000
	recTypeInode   = 3
	recTypeXattr   = 4
	recTypeExtent  = 8
	recTypeDrec    = 9
	recTypeDstream = 6
	recTypePhysExt = 2
	kindNew        = 1
	maxNameLen     = 250
)

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

func apfsCRC32C(crc uint32, p []byte) uint32 {
	for _, b := range p {
		crc = crc32cTable[byte(crc)^b] ^ (crc >> 8)
	}
	return crc
}

// drecHash 复算 APFS 的目录项名字哈希（crc32c，初值全 1，逐字符按 UTF-32LE 送）。
// 只支持 ASCII：非 ASCII 名字会走规范化，眼下没把握就别冒险。
func drecHash(name string) (uint32, error) {
	var h uint32 = 0xFFFFFFFF
	var buf [4]byte
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || c > 0x7e {
			return 0, fmt.Errorf("文件名含非 ASCII 或控制字符，暂不支持")
		}
		buf[0] = c
		buf[1] = 0
		buf[2] = 0
		buf[3] = 0
		h = apfsCRC32C(h, buf[:])
	}
	return (h & 0x3FFFFF) << 10, nil
}

// ---------------------------------------------------------------------------
// 记录编码
// ---------------------------------------------------------------------------

func wKeyHeader(id uint64, typ uint16) []byte {
	b := make([]byte, 8)
	put64(b, 0, uint64(typ&0x0f)<<60|id)
	return b
}

// catHashed 目录项键是否带哈希，由卷的不兼容特性决定（大小写不敏感或
// 规范化不敏感的卷用带哈希的键），跟节点标志位无关。
func (w *wEngine) catHashed() (bool, error) {
	flags := le64(w.vsbRaw, 0x38)
	return flags&1 != 0 || flags&8 != 0, nil
}

func (w *wEngine) drecKey(parent uint64, name string) ([]byte, error) {
	hashed, err := w.catHashed()
	if err != nil {
		return nil, err
	}
	nb := append([]byte(name), 0)
	if hashed {
		h, err := drecHash(name)
		if err != nil {
			return nil, err
		}
		k := make([]byte, 12+len(nb))
		put64(k, 0, uint64(recTypeDrec)<<60|parent)
		put32(k, 8, h|uint32(len(nb)))
		copy(k[12:], nb)
		return k, nil
	}
	k := make([]byte, 10+len(nb))
	put64(k, 0, uint64(recTypeDrec)<<60|parent)
	put16(k, 8, uint16(len(nb)))
	copy(k[10:], nb)
	return k, nil
}

func wDrecVal(fileID uint64, mode uint16, now uint64) []byte {
	b := make([]byte, 18)
	put64(b, 0, fileID)
	put64(b, 8, now)
	put16(b, 16, mode>>12)
	return b
}

func wInodeVal(id, parent uint64, mode uint16, name string, size, alloced, now uint64, flags uint64) ([]byte, error) {
	nb := append([]byte(name), 0)
	nameLen := len(nb)
	namePad := (nameLen + 7) &^ 7

	xfields := make([]byte, 0, 8+2*4+namePad+40)
	used := namePad + 40
	blob := make([]byte, 4)
	put16(blob, 0, 2)
	put16(blob, 2, uint16(used))

	xf := make([]byte, 0, 8)
	f1 := make([]byte, 4)
	f1[0] = inoExtName
	f1[1] = xfDoNotCopy
	put16(f1, 2, uint16(nameLen))
	xf = append(xf, f1...)
	f2 := make([]byte, 4)
	f2[0] = inoExtDstream
	f2[1] = xfSystemField
	put16(f2, 2, 40)
	xf = append(xf, f2...)

	data := make([]byte, 0, used)
	nbuf := make([]byte, namePad)
	copy(nbuf, nb)
	data = append(data, nbuf...)
	ds := make([]byte, 40)
	put64(ds, 0, size)
	put64(ds, 8, alloced)
	put64(ds, 16, 0)
	put64(ds, 24, size)
	put64(ds, 32, 0)
	data = append(data, ds...)

	xfields = append(xfields, blob...)
	xfields = append(xfields, xf...)
	xfields = append(xfields, data...)

	v := make([]byte, 92+len(xfields))
	put64(v, 0, parent)
	put64(v, 8, id)
	put64(v, 16, now)
	put64(v, 24, now)
	put64(v, 32, now)
	put64(v, 40, now)
	put64(v, 48, flags)
	put32(v, 56, 1) // nlink
	put32(v, 60, 0)
	put32(v, 64, 0)
	put32(v, 68, 0)
	put32(v, 72, 0)
	put32(v, 76, 0)
	put16(v, 80, mode)
	put16(v, 82, 0)
	put64(v, 84, 0)
	copy(v[92:], xfields)
	return v, nil
}

func wExtentKey(id uint64, logical uint64) []byte {
	k := make([]byte, 16)
	put64(k, 0, uint64(recTypeExtent)<<60|id)
	put64(k, 8, logical)
	return k
}

func wExtentVal(lengthBytes, paddr uint64) []byte {
	b := make([]byte, 24)
	put64(b, 0, lengthBytes)
	put64(b, 8, paddr)
	put64(b, 16, 0)
	return b
}

func wDstreamVal(refcnt uint32) []byte {
	b := make([]byte, 4)
	put32(b, 0, refcnt)
	return b
}

func wPhysExtKey(paddr uint64) []byte {
	return wKeyHeader(paddr, recTypePhysExt)
}

func wPhysExtVal(blocks uint64, owner uint64) []byte {
	b := make([]byte, 20)
	put64(b, 0, blocks|uint64(kindNew)<<60)
	put64(b, 8, owner)
	put32(b, 16, 1)
	return b
}

// ---------------------------------------------------------------------------
// 读记录
// ---------------------------------------------------------------------------

// catGet 取一条 catalog 记录的原始值。
func (w *wEngine) catGet(key []byte) ([]byte, bool, error) {
	_, idx, err := w.catFind(key)
	if err != nil {
		return nil, false, err
	}
	if idx < 0 {
		return nil, false, nil
	}
	leaf, err := w.catFindLeaf(key)
	if err != nil {
		return nil, false, err
	}
	return leaf.node.recs[idx].val, true, nil
}

// catWalk 顺序遍历 catalog 的全部记录（删除时用，频率很低）。
func (w *wEngine) catWalk(fn func(n *wnode, idx int, r wrec) error) error {
	rootP, err := w.paddrOf(uint64(w.v.sb.RootTreeOid))
	if err != nil {
		return err
	}
	var walk func(paddr uint64, depth int) error
	walk = func(paddr uint64, depth int) error {
		if depth > 16 {
			return fmt.Errorf("catalog 树过深")
		}
		n, err := w.getNode(paddr, 0, 0)
		if err != nil {
			return err
		}
		if n.level == 0 || n.flags&btnodeLeaf != 0 {
			for i, r := range n.recs {
				if err := fn(n, i, r); err != nil {
					return err
				}
			}
			return nil
		}
		for _, r := range n.recs {
			if len(r.val) < 8 {
				return fmt.Errorf("catalog 内部节点损坏")
			}
			child, err := w.paddrOf(le64(r.val, 0))
			if err != nil {
				return err
			}
			if err := walk(child, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(rootP, 0)
}

// ---------------------------------------------------------------------------
// 守卫
// ---------------------------------------------------------------------------

func (w *wEngine) checkWritable() error {
	if w.v.Encrypted {
		return fmt.Errorf("%w：卷已加密，本工具不解密也不写入", errRefuse)
	}
	if w.v.Sealed {
		return fmt.Errorf("%w：卷处于封印状态", errRefuse)
	}
	if uint64(w.v.sb.NumSnapshots) > 0 || w.v.Snaps > 0 {
		return fmt.Errorf("%w：卷上存在快照，写入会让快照与当前状态不一致", errRefuse)
	}
	if w.v.sb.FsFlags&1 != 0 { // APFS_FS_FLAGS_UNMOUNTED 之后的高位未定义，仅做保守判断
		_ = 0
	}
	return nil
}

// ---------------------------------------------------------------------------
// 目录解析
// ---------------------------------------------------------------------------

func splitPath(p string) (string, string, error) {
	p = strings.Trim(p, "/")
	if p == "" {
		return "", "", fmt.Errorf("路径不能为空")
	}
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return "", p, nil
	}
	return p[:i], p[i+1:], nil
}

// parentDir 返回父目录的 inode 号，并确认它确实是目录。
func (w *wEngine) parentDir(path string) (uint64, string, error) {
	dir, name, err := splitPath(path)
	if err != nil {
		return 0, "", err
	}
	if len(name) > maxNameLen {
		return 0, "", fmt.Errorf("文件名太长（%d 字节）", len(name))
	}
	if name == "." || name == ".." {
		return 0, "", fmt.Errorf("不支持的名字：%s", name)
	}
	oid, _, err := w.v.lookup(dir, 0)
	if err != nil {
		return 0, "", fmt.Errorf("找不到父目录：%w", err)
	}
	val, ok, err := w.catGet(wKeyHeader(uint64(oid), recTypeInode))
	if err != nil {
		return 0, "", err
	}
	if !ok || len(val) < 92 {
		return 0, "", fmt.Errorf("父目录的 inode 记录缺失")
	}
	mode := le16(val, 80)
	if mode&0xf000 != 0x4000 {
		return 0, "", fmt.Errorf("父路径不是目录")
	}
	return uint64(oid), name, nil
}

// bumpDirInode 改父目录的 nchildren 和三个时间戳。
func (w *wEngine) bumpDirInode(dirID uint64, delta int, now uint64) error {
	key := wKeyHeader(dirID, recTypeInode)
	leaf, idx, err := w.catFind(key)
	if err != nil {
		return err
	}
	if idx < 0 {
		return fmt.Errorf("父目录 inode 记录不见了")
	}
	val := append([]byte(nil), leaf.node.recs[idx].val...)
	if len(val) < 92 {
		return fmt.Errorf("父目录 inode 记录太短")
	}
	n := int64(le32(val, 56)) + int64(delta)
	if n < 0 {
		n = 0
	}
	put32(val, 56, uint32(n))
	put64(val, 24, now)
	put64(val, 32, now)
	leaf.node.recs[idx].val = val
	if _, err := leaf.node.rebuild(); err != nil {
		return err
	}
	return w.putNode(leaf.node)
}

// ---------------------------------------------------------------------------
// 文件操作
// ---------------------------------------------------------------------------

// PutFile 把 data 写成一个新文件；已存在同名项时按 replace 决定覆盖还是报错。
func (w *wEngine) PutFile(path string, data []byte, replace bool) error {
	if err := w.checkWritable(); err != nil {
		return err
	}
	dirID, name, err := w.parentDir(path)
	if err != nil {
		return err
	}
	now := uint64(time.Now().UnixNano())
	replaced := false
	dirKey, err := w.drecKey(dirID, name)
	if err != nil {
		return err
	}
	val, exists, err := w.catGet(dirKey)
	if err != nil {
		return err
	}
	if exists {
		if !replace {
			return fmt.Errorf("目标已存在：%s（要用 --replace 覆盖）", name)
		}
		if len(val) < 8 {
			return fmt.Errorf("已有目录项损坏")
		}
		if err := w.deleteFile(dirID, dirKey, now); err != nil {
			return fmt.Errorf("覆盖前删除旧文件失败：%w", err)
		}
		replaced = true
	}

	// 分配数据块（一整段连续空间）
	bs := uint64(w.bs)
	nblk := (uint64(len(data)) + bs - 1) / bs
	var paddr uint64
	if nblk > 0 {
		paddr, err = w.allocBlocks(nblk)
		if err != nil {
			return err
		}
		if err := w.writeData(paddr, data); err != nil {
			return err
		}
	}

	vsb := w.vsbRaw
	id := le64(vsb, 0xb0) // apfs_next_obj_id
	if id < 16 {
		return fmt.Errorf("卷的下一个对象号异常（%d）", id)
	}
	if nblk > 0 {
		nb := wPhysExtKey(paddr)
		if err := w.extInsert(nb, wPhysExtVal(nblk, id)); err != nil {
			return fmt.Errorf("写 extentref 失败：%w", err)
		}
	}

	mode := uint16(0x8000 | 0o644)
	inodeVal, err := wInodeVal(id, dirID, mode, name, uint64(len(data)), nblk*bs, now, inodeNoRsrc)
	if err != nil {
		return err
	}
	if err := w.catInsert(wKeyHeader(id, recTypeInode), inodeVal); err != nil {
		return fmt.Errorf("写 inode 失败：%w", err)
	}
	if err := w.catInsert(wKeyHeader(id, recTypeDstream), wDstreamVal(1)); err != nil {
		return fmt.Errorf("写数据流引用失败：%w", err)
	}
	if nblk > 0 {
		if err := w.catInsert(wExtentKey(id, 0), wExtentVal(nblk*bs, paddr)); err != nil {
			return fmt.Errorf("写数据块映射失败：%w", err)
		}
	}
	if err := w.catInsert(dirKey, wDrecVal(id, mode, now)); err != nil {
		return fmt.Errorf("写目录项失败：%w", err)
	}
	// 覆盖写时旧目录项已经在上面删掉了，子项数一增一减抵消，不能再加。
	if !replaced {
		if err := w.bumpDirInode(dirID, 1, now); err != nil {
			return err
		}
	}

	// 卷超级块计数
	put64(vsb, 0x58, le64(vsb, 0x58)+nblk) // fs_alloc_count
	put64(vsb, 0xb0, id+1)                 // next_obj_id
	put64(vsb, 0xb8, le64(vsb, 0xb8)+1)    // num_files
	put64(vsb, 0x100, now)                 // last_mod_time
	return nil
}

// deleteFile 删掉一个普通文件的全部记录（目录项、inode、数据流、extent、物理 extent）。
// 调用方负责父目录 nchildren 的增减，避免「覆盖写」时来回抖动。
func (w *wEngine) deleteFile(dirID uint64, drecKey []byte, now uint64) error {
	drecVal, ok, err := w.catGet(drecKey)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("目录项不存在")
	}
	fileID := le64(drecVal, 0)
	inode, ok, err := w.catGet(wKeyHeader(fileID, recTypeInode))
	if err != nil {
		return err
	}
	if !ok || len(inode) < 92 {
		return fmt.Errorf("inode 记录缺失（文件号 %d）", fileID)
	}
	if le16(inode, 80)&0xf000 != 0x8000 {
		return fmt.Errorf("只支持普通文件")
	}

	type hit struct {
		key []byte
		typ uint16
		val []byte
	}
	var hits []hit
	err = w.catWalk(func(n *wnode, idx int, r wrec) error {
		id, typ := catKeyID(r.key)
		if id != fileID {
			return nil
		}
		hits = append(hits, hit{key: append([]byte(nil), r.key...), typ: typ, val: append([]byte(nil), r.val...)})
		return nil
	})
	if err != nil {
		return err
	}
	if len(hits) == 0 {
		return fmt.Errorf("找不到文件 %d 的任何记录", fileID)
	}

	var freed uint64
	for _, h := range hits {
		if h.typ != recTypeExtent || len(h.val) < 24 {
			continue
		}
		length := le64(h.val, 0) & 0x00ffffffffffffff
		paddr := le64(h.val, 8)
		if paddr == 0 || length == 0 {
			continue
		}
		n := length / uint64(w.bs)
		if err := w.freeRange(paddr, n); err != nil {
			return err
		}
		freed += n
		if err := w.extDelete(wPhysExtKey(paddr)); err != nil {
			return err
		}
	}
	for _, h := range hits {
		if err := w.catDelete(h.key); err != nil {
			return err
		}
	}
	if err := w.catDelete(drecKey); err != nil {
		return err
	}
	vsb := w.vsbRaw
	put64(vsb, 0x58, le64(vsb, 0x58)-freed)
	put64(vsb, 0xb8, le64(vsb, 0xb8)-1)
	put64(vsb, 0x100, now)
	return nil
}

// DeletePath 删掉卷内某个普通文件。
func (w *wEngine) DeletePath(path string) error {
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
	now := uint64(time.Now().UnixNano())
	drecVal, ok, err := w.catGet(dirKey)
	if err != nil {
		return err
	}
	if !ok || len(drecVal) < 18 {
		return fmt.Errorf("目标不存在：%s", name)
	}
	id := le64(drecVal, 0)
	inode, ok, err := w.catGet(wKeyHeader(id, recTypeInode))
	if err != nil {
		return err
	}
	if !ok || len(inode) < 92 {
		return fmt.Errorf("目标 inode 记录缺失（%d）", id)
	}
	if le16(inode, 80)&0xf000 == 0x4000 { // 目录走 rmdir 逻辑
		if err := w.deleteDir(dirKey, now); err != nil {
			return fmt.Errorf("删目录失败：%w", err)
		}
		return w.bumpDirInode(dirID, -1, now)
	}
	if err := w.deleteFile(dirID, dirKey, now); err != nil {
		return err
	}
	return w.bumpDirInode(dirID, -1, now)
}

// freeRange 把一段物理块重新标记为空闲。
func (w *wEngine) freeRange(paddr uint64, n uint64) error {
	for n > 0 {
		var c *wChunk
		for _, ch := range w.chunks {
			if paddr >= ch.addr && paddr < ch.addr+uint64(ch.count) {
				c = ch
				break
			}
		}
		if c == nil {
			return fmt.Errorf("块 %d 不属于任何 chunk", paddr)
		}
		end := c.addr + uint64(c.count)
		if paddr+n < end {
			end = paddr + n
		}
		for b := paddr; b < end; b++ {
			idx := b - c.addr
			if !bitSet(c.bmap, idx) {
				return fmt.Errorf("块 %d 本来就是空闲的，账目不一致", b)
			}
			bitSetOff(c.bmap, idx)
		}
		w.bitmaps[c.bmapAddr] = c.bmap
		n -= end - paddr
		paddr = end
	}
	return nil
}
