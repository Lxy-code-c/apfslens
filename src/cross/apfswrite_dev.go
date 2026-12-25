package main

// APFS 写入引擎（第一层）：块设备、校验和、B 树节点的解析与重建。
//
// 这一层只做「按块读写 + 校验和 + 节点编解码」，不理解目录和文件。
// 设计约束（都是有意为之）：
//   - 所有改动先在内存里排队，最后一次性提交；提交前把原块存进内存日志，
//     任何一步失败就按日志回滚，绝不留下写了一半的镜像。
//   - 节点一律「整块重排」而不是就地打补丁：把记录读出来、改完、按规范重新
//     铺一遍 TOC / key 区 / value 区，校验和最后算。这样不会踩到旧节点里的
//     空间碎片，也不会出现偏移算错却看起来「能用」的半损坏节点。
//   - 不申请新元数据块、不做节点分裂：涉及结构变动的操作一律明确拒绝。

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
)

// ---------------------------------------------------------------------------
// 校验和（APFS 用 Fletcher-64，校验范围是对象头之后的所有字节）
// ---------------------------------------------------------------------------

func apfsFletcher64(b []byte) uint64 {
	var sum1, sum2 uint64
	n := len(b) / 4
	for i := 0; i < n; i++ {
		sum1 += uint64(binary.LittleEndian.Uint32(b[i*4:]))
		sum2 += sum1
	}
	c1 := sum1 + sum2
	c1 = 0xFFFFFFFF - c1%0xFFFFFFFF
	c2 := sum1 + c1
	c2 = 0xFFFFFFFF - c2%0xFFFFFFFF
	return (c2 << 32) | c1
}

// apfsSetCksum 重新计算对象校验和（前 8 字节是 cksum，不参与计算）。
func apfsSetCksum(b []byte) {
	if len(b) < 8 {
		return
	}
	for i := 0; i < 8; i++ {
		b[i] = 0
	}
	binary.LittleEndian.PutUint64(b[0:], apfsFletcher64(b[8:]))
}

func apfsCksumOK(b []byte) bool {
	if len(b) < 8 {
		return false
	}
	got := binary.LittleEndian.Uint64(b[0:])
	tmp := make([]byte, len(b))
	copy(tmp, b)
	for i := 0; i < 8; i++ {
		tmp[i] = 0
	}
	return got == apfsFletcher64(tmp[8:])
}

// ---------------------------------------------------------------------------
// 块设备：带内存日志的可回滚写入
// ---------------------------------------------------------------------------

// wBackend 是可写块设备的抽象：Linux/macOS 传 *os.File，Windows 传
// winDevice（它自己有 ReadAt/WriteAt/Sync，句柄不是 *os.File）。
type wBackend interface {
	ReadAt(p []byte, off int64) (int, error)
	WriteAt(p []byte, off int64) (int, error)
	Sync() error
}

type wdev struct {
	f     wBackend
	base  int64
	bs    int
	dirty map[uint64][]byte
	orig  map[uint64][]byte
	order []uint64
	last  map[uint64][]byte // 提交后用于回读校验
}

func openWDev(f wBackend, base int64, bs int) *wdev {
	return &wdev{f: f, base: base, bs: bs, dirty: map[uint64][]byte{}, orig: map[uint64][]byte{}, last: map[uint64][]byte{}}
}

func (d *wdev) readBlock(bno uint64) ([]byte, error) {
	if b, ok := d.dirty[bno]; ok {
		out := make([]byte, len(b))
		copy(out, b)
		return out, nil
	}
	buf := make([]byte, d.bs)
	if _, err := d.f.ReadAt(buf, d.base+int64(bno)*int64(d.bs)); err != nil {
		return nil, fmt.Errorf("读块 %d 失败：%w", bno, err)
	}
	return buf, nil
}

func (d *wdev) stage(bno uint64, b []byte) error {
	if len(b) != d.bs {
		return fmt.Errorf("块 %d 长度 %d 与块大小 %d 不符", bno, len(b), d.bs)
	}
	if _, ok := d.orig[bno]; !ok {
		old, err := d.readBlock(bno)
		if err != nil {
			return err
		}
		d.orig[bno] = old
		d.order = append(d.order, bno)
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	d.dirty[bno] = cp
	return nil
}

func (d *wdev) stageMulti(first uint64, b []byte) error {
	for i := 0; i < len(b)/d.bs; i++ {
		if err := d.stage(first+uint64(i), b[i*d.bs:(i+1)*d.bs]); err != nil {
			return err
		}
	}
	return nil
}

func (d *wdev) writeOrdered(bnos []uint64) error {
	for _, bno := range bnos {
		b, ok := d.dirty[bno]
		if !ok {
			continue
		}
		if _, err := d.f.WriteAt(b, d.base+int64(bno)*int64(d.bs)); err != nil {
			return fmt.Errorf("写块 %d 失败：%w", bno, err)
		}
	}
	return d.f.Sync()
}

// commit 按「数据/元数据 → 检查点超级块 → 块 0 镜像」三段写入并逐段落盘，
// 任何一段失败都按日志把已经写下去的块原样写回。
func (d *wdev) commit(lastBlocks []uint64) error {
	isLast := map[uint64]bool{}
	for _, b := range lastBlocks {
		isLast[b] = true
	}
	var early, late []uint64
	for _, bno := range d.order {
		if isLast[bno] {
			late = append(late, bno)
		} else {
			early = append(early, bno)
		}
	}
	sort.Slice(early, func(i, j int) bool { return early[i] < early[j] })
	if err := d.writeOrdered(early); err != nil {
		d.rollback()
		return err
	}
	// 检查点超级块最后写：它一旦落地，前面的改动才算「正式生效」。
	sort.Slice(late, func(i, j int) bool { return late[i] > late[j] }) // 块 0 留在最后
	if err := d.writeOrdered(late); err != nil {
		d.rollback()
		return err
	}
	if err := d.f.Sync(); err != nil {
		d.rollback()
		return err
	}
	// 回读校验：写完立刻读会命中页缓存，所以先 Sync 再读。
	for _, bno := range d.order {
		want := d.dirty[bno]
		got := make([]byte, d.bs)
		if _, err := d.f.ReadAt(got, d.base+int64(bno)*int64(d.bs)); err != nil {
			d.rollback()
			return fmt.Errorf("回读块 %d 失败：%w", bno, err)
		}
		if !equalBytes(want, got) {
			d.rollback()
			return fmt.Errorf("回读块 %d 与写入内容不一致，已回滚", bno)
		}
	}
	return nil
}

func (d *wdev) rollback() {
	for _, bno := range d.order {
		if old, ok := d.orig[bno]; ok {
			_, _ = d.f.WriteAt(old, d.base+int64(bno)*int64(d.bs))
		}
	}
	_ = d.f.Sync()
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

func le16(b []byte, off int) uint16 { return binary.LittleEndian.Uint16(b[off:]) }
func le32(b []byte, off int) uint32 { return binary.LittleEndian.Uint32(b[off:]) }
func le64(b []byte, off int) uint64 { return binary.LittleEndian.Uint64(b[off:]) }

func put16(b []byte, off int, v uint16) { binary.LittleEndian.PutUint16(b[off:], v) }
func put32(b []byte, off int, v uint32) { binary.LittleEndian.PutUint32(b[off:], v) }
func put64(b []byte, off int, v uint64) { binary.LittleEndian.PutUint64(b[off:], v) }

var errNoRoom = errors.New("节点剩余空间不足")

// ---------------------------------------------------------------------------
// B 树节点
// ---------------------------------------------------------------------------

const (
	btnHdrSize      = 0x38 // 对象头 0x20 + flags/level/nkeys 8 + 4 个 nloc 16
	btInfoSize      = 40
	kvlocSize       = 8
	kvoffSize       = 4
	minTocVar       = 128 // apfsck 要求可边长节点 TOC 区至少 2*8 条 kvloc
	btnodeRoot      = 0x0001
	btnodeLeaf      = 0x0002
	btnodeFixedKV   = 0x0004
	btnodeHashed    = 0x0008
	btnodeNoheader  = 0x0010
	objTypeBtree    = 0x0002
	objTypeBtreeNd  = 0x0003
	objTypeFS       = 0x000d
	objTypeFSTree   = 0x000e
	objTypeBlockRef = 0x000f
	objTypeSnapMeta = 0x0010
)

type wrec struct {
	key []byte
	val []byte
}

type wnode struct {
	paddr uint64
	raw   []byte
	bs    int

	flags uint16
	level uint16
	nkeys uint32
	recs  []wrec

	// 头里带的是原始 TOC 长度与空闲区，重建时只用来参考
	tocLen int
	free   int

	// 定长 key/value 的树（对象映射、空闲队列等）靠这两个值定位记录
	fixedKeyLen int
	fixedValLen int
}

// parseWNode 解析节点；定长 key/value 的树（对象映射、空闲队列）要给出固定长度，
// 变长树（catalog、extentref）两个都填 0。
func parseWNode(paddr uint64, raw []byte, fixedKeyLen, fixedValLen int) (*wnode, error) {
	if len(raw) < btnHdrSize {
		return nil, fmt.Errorf("节点 %d 太短", paddr)
	}
	n := &wnode{paddr: paddr, raw: raw, bs: len(raw), fixedKeyLen: fixedKeyLen, fixedValLen: fixedValLen}
	n.flags = le16(raw, 0x20)
	n.level = le16(raw, 0x22)
	n.nkeys = le32(raw, 0x24)
	tocOff := int(le16(raw, 0x28))
	tocLen := int(le16(raw, 0x2a))
	freeOff := int(le16(raw, 0x2c))
	freeLen := int(le16(raw, 0x2e))
	if tocOff != 0 {
		return nil, fmt.Errorf("节点 %d 的 TOC 偏移异常（%d）", paddr, tocOff)
	}
	if n.nkeys > 65535 || int(n.nkeys)*kvlocSize > len(raw) {
		return nil, fmt.Errorf("节点 %d 的记录数异常（%d）", paddr, n.nkeys)
	}
	tocStart := btnHdrSize
	keyArea := tocStart + tocLen
	freeStart := keyArea + freeOff
	dataStart := freeStart + freeLen
	n.tocLen = tocLen
	n.free = freeLen
	isRoot := n.flags&btnodeRoot != 0
	areaEnd := len(raw)
	if isRoot {
		areaEnd -= btInfoSize
	}
	if dataStart > areaEnd || keyArea > dataStart {
		return nil, fmt.Errorf("节点 %d 布局越界（key=%d data=%d end=%d）", paddr, keyArea, dataStart, areaEnd)
	}
	fixed := n.flags&btnodeFixedKV != 0
	n.recs = make([]wrec, 0, n.nkeys)
	for i := 0; i < int(n.nkeys); i++ {
		var koff, klen, voff, vlen int
		if fixed {
			p := tocStart + i*kvoffSize
			koff = int(le16(raw, p))
			voff = int(le16(raw, p+2))
			klen = fixedKeyLen
			vlen = fixedValLen
			if voff == 0xffff { // 空闲队列里允许「没有值」的记录
				voff, vlen = 0, 0
			}
		} else {
			p := tocStart + i*kvlocSize
			koff = int(le16(raw, p))
			klen = int(le16(raw, p+2))
			voff = int(le16(raw, p+4))
			vlen = int(le16(raw, p+6))
		}
		if keyArea+koff+klen > len(raw) {
			return nil, fmt.Errorf("节点 %d 第 %d 条 key 越界", paddr, i)
		}
		if vlen == 0 {
			n.recs = append(n.recs, wrec{key: append([]byte(nil), raw[keyArea+koff:keyArea+koff+klen]...)})
			continue
		}
		if voff <= 0 {
			return nil, fmt.Errorf("节点 %d 第 %d 条记录越界", paddr, i)
		}
		areaLen := areaEnd - dataStart
		valStart := dataStart + areaLen - voff
		if valStart < dataStart || valStart+vlen > areaEnd {
			return nil, fmt.Errorf("节点 %d 第 %d 条 value 越界", paddr, i)
		}
		n.recs = append(n.recs, wrec{
			key: append([]byte(nil), raw[keyArea+koff:keyArea+koff+klen]...),
			val: append([]byte(nil), raw[valStart:valStart+vlen]...),
		})
	}
	return n, nil
}

// rebuild 把记录按规范重新铺满节点：TOC（表头 56 字节之后）、key 顺排、value 从尾部倒排。
func (n *wnode) rebuild() ([]byte, error) {
	bs := n.bs
	isRoot := n.flags&btnodeRoot != 0
	areaEnd := bs
	if isRoot {
		areaEnd -= btInfoSize
	}
	nkeys := len(n.recs)
	var tocLen int
	if n.flags&btnodeFixedKV != 0 {
		tocLen = n.tocLen
	} else {
		tocLen = nkeys * kvlocSize
		if tocLen < minTocVar {
			tocLen = minTocVar
		}
		if tocLen > areaEnd-btnHdrSize {
			return nil, errNoRoom
		}
	}
	keyStart := btnHdrSize + tocLen
	var keyLen, valLen int
	for _, r := range n.recs {
		keyLen += len(r.key)
		valLen += len(r.val)
	}
	if keyStart+keyLen+valLen > areaEnd {
		return nil, errNoRoom
	}
	out := make([]byte, bs)
	// 对象头原样保留（oid/xid/type/subtype 不动），校验和最后重算。
	copy(out[0:btnHdrSize], n.raw[0:btnHdrSize])
	if isRoot {
		copy(out[bs-btInfoSize:], n.raw[bs-btInfoSize:])
	}
	put16(out, 0x20, n.flags)
	put16(out, 0x22, n.level)
	put32(out, 0x24, uint32(nkeys))
	put16(out, 0x28, 0)
	put16(out, 0x2a, uint16(tocLen))
	put16(out, 0x2c, uint16(keyLen))
	put16(out, 0x2e, uint16(areaEnd-keyStart-keyLen-valLen))
	put16(out, 0x30, 0xffff) // key_free_list.off
	put16(out, 0x32, 0)
	put16(out, 0x34, 0xffff) // val_free_list.off
	put16(out, 0x36, 0)

	koff := 0
	voff := 0
	valEnd := areaEnd
	for i, r := range n.recs {
		copy(out[keyStart+koff:], r.key)
		vstart := valEnd - voff - len(r.val)
		copy(out[vstart:], r.val)
		if n.flags&btnodeFixedKV != 0 {
			p := btnHdrSize + i*4
			put16(out, p, uint16(koff))
			if len(r.val) == 0 {
				put16(out, p+2, 0xffff)
			} else {
				put16(out, p+2, uint16(voff+len(r.val)))
			}
		} else {
			p := btnHdrSize + i*kvlocSize
			put16(out, p, uint16(koff))
			put16(out, p+2, uint16(len(r.key)))
			put16(out, p+4, uint16(voff+len(r.val))) // 从 value 区尾部倒数的距离
			put16(out, p+6, uint16(len(r.val)))
		}
		koff += len(r.key)
		voff += len(r.val)
	}
	apfsSetCksum(out)
	return out, nil
}

// freeRoom 返回还能塞多少字节（key+value，不含 TOC）。
func (n *wnode) freeRoom() int {
	bs := n.bs
	if n.flags&btnodeRoot != 0 {
		bs -= btInfoSize
	}
	tocLen := n.tocLen
	if n.flags&btnodeFixedKV == 0 {
		if l := len(n.recs) * kvlocSize; l > tocLen {
			tocLen = l
		}
		if tocLen < minTocVar {
			tocLen = minTocVar
		}
	}
	used := 0
	for _, r := range n.recs {
		used += len(r.key) + len(r.val)
	}
	return bs - btnHdrSize - tocLen - used
}

func (n *wnode) clone() *wnode {
	c := *n
	c.recs = make([]wrec, len(n.recs))
	for i, r := range n.recs {
		c.recs[i] = wrec{key: append([]byte(nil), r.key...), val: append([]byte(nil), r.val...)}
	}
	return &c
}

var _ = io.EOF
