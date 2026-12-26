package main

// APFS 写入引擎（第二层）：找检查点、读空间管理器、遍历容器/卷对象映射、
// 在 B 树里定位与插入记录、分配数据块、重建检查点。
//
// 这一层不理解「文件」，只提供：按 key 找叶子、往叶子里插/删一条记录、
// 申请几块连续空间、把改动连同新检查点一起提交。

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
)

const (
	objTypeOmap    = 0x000b
	objTypeCkptMap = 0x000c
	objTypeSpace   = 0x0005
	objTypeCIB     = 0x0007
	objTypeCAB     = 0x0006

	objFlagEphemeral = 0x80000000
	objFlagPhysical  = 0x40000000
)

var errNoSpace = errors.New("卷内没有足够的连续空闲块")

type omapRec struct {
	oid   uint64
	xid   uint64
	paddr uint64
	flags uint32
}

type wChunk struct {
	addr     uint64
	count    uint32
	bmapAddr uint64
	bmap     []byte
	ciBlock  uint64
	ciIndex  int
}

type wEngine struct {
	d      *wdev
	c      *apfsContainer
	v      *apfsVolume
	bs     int
	blocks uint64

	nxBlock uint64
	nxRaw   []byte
	xid     uint64

	descBase   uint64
	descBlocks uint32
	descIndex  uint32
	descNext   uint32
	descLen    uint32
	dataIndex  uint32
	dataNext   uint32
	dataLen    uint32
	mapPaddrs  []uint64
	ephMaps    []wEphMap

	vsbPaddr uint64
	vsbRaw   []byte

	smPaddr  uint64
	smRaw    []byte
	smBlocks int
	chunks   []*wChunk

	omapIdx []omapRec

	// 已暂存的树节点（paddr → 节点），避免同一节点在一个事务里被读两次而互相覆盖
	staged map[uint64]*wnode
	// 已暂存的位图/CIB 块
	bitmaps map[uint64][]byte

	allocCount uint64   // 本事务新分配的块数
	warnings   []string // 不致命但要提醒用户的判断
}

type wEphMap struct {
	typ    uint32
	subtyp uint32
	size   uint32
	oid    uint64
	paddr  uint64
}

func (w *wEngine) readBlock(bno uint64) ([]byte, error) { return w.d.readBlock(bno) }

// openWEngine 把引擎挂到一个已经解析好的只读卷上。
func openWEngine(d *wdev, c *apfsContainer, v *apfsVolume) (*wEngine, error) {
	w := &wEngine{
		d: d, c: c, v: v, bs: d.bs,
		blocks:  uint64(c.size) / uint64(d.bs),
		staged:  map[uint64]*wnode{},
		bitmaps: map[uint64][]byte{},
	}
	if err := w.loadCheckpoint(); err != nil {
		return nil, err
	}
	if err := w.loadSpaceman(); err != nil {
		return nil, err
	}
	if err := w.loadOmapIndex(); err != nil {
		return nil, err
	}
	w.vsbPaddr = v.paddr
	raw, err := w.readBlock(v.paddr)
	if err != nil {
		return nil, err
	}
	if le32(raw, 0x20) != 0x42535041 {
		return nil, fmt.Errorf("卷超级块魔数不对")
	}
	w.vsbRaw = raw

	// unmount_time 为 0 说明这卷没被干净卸载过（也可能正被系统挂着）。
	// 被系统挂载中使用时写盘会与内核缓存互相打架，这里只提醒、不强行拒绝。
	if le64(raw, 0x40) == 0 {
		w.warnings = append(w.warnings, "该卷 unmount_time 为 0：看起来没有干净卸载过。如果它此刻正被系统挂载使用，写入会与系统缓存冲突，请先卸载再写。")
	}
	return w, nil
}

// loadCheckpoint 在检查点描述符区里找 xid 最大的超级块，并读出它的映射表。
func (w *wEngine) loadCheckpoint() error {
	b0, err := w.readBlock(0)
	if err != nil {
		return err
	}
	if le32(b0, 0x20) != 0x4253584E {
		return fmt.Errorf("不是 APFS 容器（块 0 魔数不符）")
	}
	w.descBase = le64(b0, 0x70)
	w.descBlocks = le32(b0, 0x68)
	if w.descBlocks == 0 || w.descBlocks > 10000 {
		return fmt.Errorf("检查点描述符区大小异常（%d）", w.descBlocks)
	}
	var bestXid uint64
	var bestOff uint32
	var best []byte
	for i := uint32(0); i < w.descBlocks; i++ {
		raw, err := w.readBlock(w.descBase + uint64(i))
		if err != nil {
			return err
		}
		if le32(raw, 0x20) != 0x4253584E {
			continue
		}
		if !apfsCksumOK(raw) {
			continue
		}
		x := le64(raw, 0x10)
		if x > bestXid {
			bestXid, bestOff, best = x, i, raw
		}
	}
	if best == nil {
		return fmt.Errorf("检查点描述符区里没有可用的容器超级块")
	}
	w.nxBlock = w.descBase + uint64(bestOff)
	w.nxRaw = best
	w.xid = bestXid

	w.descIndex = le32(best, 0x88)
	w.descNext = le32(best, 0x80)
	w.descLen = le32(best, 0x8C)
	w.dataIndex = le32(best, 0x90)
	w.dataNext = le32(best, 0x84)
	w.dataLen = le32(best, 0x94)
	if w.descLen == 0 || w.descLen > w.descBlocks {
		return fmt.Errorf("检查点长度异常（%d）", w.descLen)
	}
	if w.descIndex >= w.descBlocks || w.descNext >= w.descBlocks {
		return fmt.Errorf("检查点索引越界")
	}

	// 映射块紧挨在超级块前面，按环序往回数 desc_len-1 块。
	for k := uint32(1); k < w.descLen; k++ {
		off := (bestOff + w.descBlocks - k) % w.descBlocks
		paddr := w.descBase + uint64(off)
		raw, err := w.readBlock(paddr)
		if err != nil {
			return err
		}
		if le32(raw, 0x18)&0xffff != objTypeCkptMap {
			return fmt.Errorf("检查点映射块 %d 类型不对", paddr)
		}
		count := int(le32(raw, 0x24))
		if count < 0 || 0x28+count*40 > len(raw) {
			return fmt.Errorf("检查点映射块 %d 条目数异常", paddr)
		}
		w.mapPaddrs = append([]uint64{paddr}, w.mapPaddrs...)
		for i := 0; i < count; i++ {
			p := 0x28 + i*40
			m := wEphMap{
				typ:    le32(raw, p),
				subtyp: le32(raw, p+4),
				size:   le32(raw, p+8),
				oid:    le64(raw, p+24),
				paddr:  le64(raw, p+32),
			}
			w.ephMaps = append(w.ephMaps, m)
		}
	}
	if len(w.mapPaddrs) == 0 {
		return fmt.Errorf("找不到检查点映射块")
	}
	return nil
}

// loadSpaceman 读空间管理器和各 chunk 的分配位图。
func (w *wEngine) loadSpaceman() error {
	var sm *wEphMap
	for i := range w.ephMaps {
		if w.ephMaps[i].typ&0xffff == objTypeSpace {
			sm = &w.ephMaps[i]
			break
		}
	}
	if sm == nil {
		return fmt.Errorf("检查点里没有空间管理器映射")
	}
	n := int(sm.size) / w.bs
	if n <= 0 {
		n = 1
	}
	w.smPaddr = sm.paddr
	w.smBlocks = n
	raw := make([]byte, n*w.bs)
	for i := 0; i < n; i++ {
		b, err := w.readBlock(sm.paddr + uint64(i))
		if err != nil {
			return err
		}
		copy(raw[i*w.bs:], b)
	}
	if !apfsCksumOK(raw) {
		return fmt.Errorf("空间管理器校验和不正确")
	}
	w.smRaw = raw

	if int(le32(raw, 0x20)) != w.bs {
		return fmt.Errorf("空间管理器的块大小与容器不一致")
	}
	blocksPerChunk := le32(raw, 0x24)
	chunksPerCIB := le32(raw, 0x28)
	cibsPerCAB := le32(raw, 0x2c)
	_ = cibsPerCAB
	dev := 0x30
	cibCount := le32(raw, dev+16)
	cabCount := le32(raw, dev+20)
	addrOff := int(le32(raw, dev+32))
	if cibCount == 0 {
		return fmt.Errorf("空间管理器没有 chunk 索引块")
	}
	if chunksPerCIB == 0 || blocksPerChunk == 0 {
		return fmt.Errorf("空间管理器的 chunk 参数异常")
	}

	var cibAddrs []uint64
	if cabCount == 0 {
		for i := uint32(0); i < cibCount; i++ {
			p := addrOff + int(i)*8
			if p+8 > len(raw) {
				return fmt.Errorf("chunk 索引地址越界")
			}
			cibAddrs = append(cibAddrs, le64(raw, p))
		}
	} else {
		for c := uint32(0); c < cabCount; c++ {
			p := addrOff + int(c)*8
			if p+8 > len(raw) {
				return fmt.Errorf("chunk 索引地址越界")
			}
			cabP := le64(raw, p)
			cab, err := w.readBlock(cabP)
			if err != nil {
				return err
			}
			if le32(cab, 0x18)&0xffff != objTypeCAB {
				return fmt.Errorf("chunk 地址块 %d 类型不对", cabP)
			}
			cnt := int(le32(cab, 0x28))
			off := 0x28
			if len(cab) < off+cnt*8 {
				return fmt.Errorf("chunk 地址块 %d 内容越界", cabP)
			}
			for i := 0; i < cnt; i++ {
				cibAddrs = append(cibAddrs, le64(cab, off+i*8))
			}
		}
	}

	for _, cibP := range cibAddrs {
		cib, err := w.readBlock(cibP)
		if err != nil {
			return err
		}
		if le32(cib, 0x18)&0xffff != objTypeCIB {
			return fmt.Errorf("chunk 信息块 %d 类型不对", cibP)
		}
		cnt := int(le32(cib, 0x28))
		if cnt < 0 || 0x28+cnt*32 > len(cib) {
			return fmt.Errorf("chunk 信息块 %d 条目数异常", cibP)
		}
		for i := 0; i < cnt; i++ {
			p := 0x28 + i*32
			ci := &wChunk{
				addr:     le64(cib, p+8),
				count:    le32(cib, p+16),
				bmapAddr: le64(cib, p+24),
				ciBlock:  cibP,
				ciIndex:  i,
			}
			if ci.count == 0 {
				continue
			}
			bm, err := w.readBlock(ci.bmapAddr)
			if err != nil {
				return err
			}
			ci.bmap = bm
			w.chunks = append(w.chunks, ci)
		}
	}
	if len(w.chunks) == 0 {
		return fmt.Errorf("空间管理器里没有可用 chunk")
	}
	_ = blocksPerChunk
	return nil
}

// loadOmapIndex 把卷对象映射树整棵读进内存。对象映射的记录数等于虚拟对象
// （各棵树的节点）数量，通常几千条，整棵读进来比每写一条都做一次查找简单可靠。
func (w *wEngine) loadOmapIndex() error {
	omapOid := uint64(w.v.sb.OmapOid)
	if omapOid == 0 {
		return fmt.Errorf("卷没有对象映射")
	}
	omap, err := w.readBlock(omapOid)
	if err != nil {
		return err
	}
	if le32(omap, 0x18)&0xffff != objTypeOmap {
		return fmt.Errorf("卷对象映射对象类型不对")
	}
	root := le64(omap, 0x30)
	if root == 0 {
		return fmt.Errorf("卷对象映射没有根节点")
	}
	var walk func(paddr uint64, depth int) error
	walk = func(paddr uint64, depth int) error {
		if depth > 12 {
			return fmt.Errorf("对象映射树过深")
		}
		raw, err := w.readBlock(paddr)
		if err != nil {
			return err
		}
		valLen := 8
		if le16(raw, 0x22) == 0 {
			valLen = 16
		}
		n, err := parseWNode(paddr, raw, 16, valLen)
		if err != nil {
			return err
		}
		if n.level == 0 {
			for _, r := range n.recs {
				if len(r.key) < 16 || len(r.val) < 16 {
					continue
				}
				if len(r.val) < 16 {
					continue
				}
				w.omapIdx = append(w.omapIdx, omapRec{
					oid:   le64(r.key, 0),
					xid:   le64(r.key, 8),
					paddr: le64(r.val, 8),
				})
			}
			return nil
		}
		for _, r := range n.recs {
			if len(r.val) < 8 {
				continue
			}
			if err := walk(le64(r.val, 0), depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root, 0); err != nil {
		return err
	}
	sort.Slice(w.omapIdx, func(i, j int) bool {
		if w.omapIdx[i].oid != w.omapIdx[j].oid {
			return w.omapIdx[i].oid < w.omapIdx[j].oid
		}
		return w.omapIdx[i].xid < w.omapIdx[j].xid
	})
	return nil
}

// paddrOf 把一个虚拟对象号换成物理块号（取不超过「本事务即将提交的 xid」的最大 xid）。
// 上限给到 xid+1，是因为分裂出来的新节点要等 commit 才换 xid，期间 refreshInfo 还得查得到。
func (w *wEngine) paddrOf(oid uint64) (uint64, error) {
	lim := w.xid + 1 // 分裂出来的新节点要等 commit 才换 xid，期间查询也给到 xid+1
	i := sort.Search(len(w.omapIdx), func(i int) bool {
		if w.omapIdx[i].oid != oid {
			return w.omapIdx[i].oid > oid
		}
		return w.omapIdx[i].xid > lim
	})
	// 回退到同一 oid 里 xid 最大的那条
	best := -1
	for j := i - 1; j >= 0; j-- {
		if w.omapIdx[j].oid != oid {
			break
		}
		if w.omapIdx[j].xid <= lim {
			best = j
			break
		}
	}
	if best < 0 {
		return 0, fmt.Errorf("对象映射里找不到对象 0x%x", oid)
	}
	return w.omapIdx[best].paddr, nil
}

// getNode 读一个节点（优先返回事务里已经改过的版本）。
func (w *wEngine) getNode(paddr uint64, fixedKeyLen, fixedValLen int) (*wnode, error) {
	if n, ok := w.staged[paddr]; ok {
		c := n.clone()
		return c, nil
	}
	raw, err := w.readBlock(paddr)
	if err != nil {
		return nil, fmt.Errorf("读节点 %d 失败：%w", paddr, err)
	}
	n, err := parseWNode(paddr, raw, fixedKeyLen, fixedValLen)
	if err != nil {
		return nil, fmt.Errorf("解析节点 %d 失败：%w", paddr, err)
	}
	return n, nil
}

func (w *wEngine) putNode(n *wnode) error {
	w.staged[n.paddr] = n.clone()
	return nil
}

// ---------------------------------------------------------------------------
// 键比较（catalog：id、类型、number、名字）
// ---------------------------------------------------------------------------

func catKeyID(k []byte) (uint64, uint16) {
	v := le64(k, 0)
	return v & 0x0fffffffffffffff, uint16(v >> 60)
}

func catKeyNum(k []byte) uint32 {
	if len(k) < 12 {
		return 0
	}
	return le32(k, 8) &^ 0x3ff
}

func catKeyName(k []byte) []byte {
	switch catKeyType(k) {
	case 9:
		if len(k) < 12 {
			return nil
		}
		return k[12:]
	case 4, 5, 7, 10, 11, 12, 13, 14, 15, 16, 17, 18:
		if len(k) < 10 {
			return nil
		}
		return k[10:]
	}
	return nil
}

func catKeyType(k []byte) uint16 {
	_, t := catKeyID(k)
	return t
}

func cmpCatKey(a, b []byte) int {
	aid, at := catKeyID(a)
	bid, bt := catKeyID(b)
	if aid != bid {
		if aid < bid {
			return -1
		}
		return 1
	}
	if at != bt {
		if at < bt {
			return -1
		}
		return 1
	}
	an, bn := catKeyNum(a), catKeyNum(b)
	if at == 9 && an != bn {
		if an < bn {
			return -1
		}
		return 1
	}
	return bytes.Compare(catKeyName(a), catKeyName(b))
}

func cmpExtrefKey(a, b []byte) int {
	aid, at := catKeyID(a)
	bid, bt := catKeyID(b)
	if aid != bid {
		if aid < bid {
			return -1
		}
		return 1
	}
	if at != bt {
		if at < bt {
			return -1
		}
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// catalog 树：定位叶子
// ---------------------------------------------------------------------------

type catLeaf struct {
	node *wnode
	path []uint64 // 从根到叶的父节点 paddr 列表
	idxs []int    // 每层选中的子下标
}

// catFindLeaf 找到应该包含 key 的叶子节点。返回的叶子是「已暂存副本」。
func (w *wEngine) catFindLeaf(key []byte) (*catLeaf, error) {
	rootP, err := w.paddrOf(uint64(w.v.sb.RootTreeOid))
	if err != nil {
		return nil, err
	}
	leaf := &catLeaf{}
	cur := rootP
	for depth := 0; depth < 16; depth++ {
		n, err := w.getNode(cur, 0, 0)
		if err != nil {
			return nil, err
		}
		if n.flags&btnodeLeaf != 0 || n.level == 0 {
			leaf.node = n
			return leaf, nil
		}
		idx := 0
		for i := 0; i < len(n.recs); i++ {
			if cmpCatKey(n.recs[i].key, key) <= 0 {
				idx = i
			} else {
				break
			}
		}
		if len(n.recs) == 0 {
			return nil, fmt.Errorf("catalog 内部节点没有记录")
		}
		if len(n.recs[idx].val) < 8 {
			return nil, fmt.Errorf("catalog 内部节点子指针损坏")
		}
		childOid := le64(n.recs[idx].val, 0)
		childP, err := w.paddrOf(childOid)
		if err != nil {
			return nil, err
		}
		leaf.path = append(leaf.path, cur)
		leaf.idxs = append(leaf.idxs, idx)
		cur = childP
	}
	return nil, fmt.Errorf("catalog 树层次过深")
}

// catFind 在 catalog 里精确查找一条记录，返回叶子与下标。
func (w *wEngine) catFind(key []byte) (*catLeaf, int, error) {
	leaf, err := w.catFindLeaf(key)
	if err != nil {
		return nil, -1, err
	}
	for i, r := range leaf.node.recs {
		if cmpCatKey(r.key, key) == 0 {
			return leaf, i, nil
		}
	}
	return leaf, -1, nil
}

// catInsert 往 catalog 里插一条记录；叶子放不下就报错（不做节点分裂）。
func (w *wEngine) catInsert(key, val []byte) error {
	leaf, err := w.catFindLeaf(key)
	if err != nil {
		return err
	}
	n := leaf.node
	pos := len(n.recs)
	for i, r := range n.recs {
		c := cmpCatKey(r.key, key)
		if c == 0 {
			return fmt.Errorf("catalog 里已存在相同键")
		}
		if c > 0 {
			pos = i
			break
		}
	}
	n.recs = append(n.recs, wrec{})
	copy(n.recs[pos+1:], n.recs[pos:])
	n.recs[pos] = wrec{key: append([]byte(nil), key...), val: append([]byte(nil), val...)}
	if _, err := n.rebuild(); err != nil {
		// 放不下：根就是叶子的话，切两片 + 建新根，而不是直接报错
		if errors.Is(err, errNoRoom) {
			return w.catInsertSplit(leaf, n.recs)
		}
		return err
	}
	return w.putNode(n)
}

// catUpdate 把已存在键的值换掉（键与位置都不变），只用于改 inode、改目录项这类原地更新。
func (w *wEngine) catUpdate(key, val []byte) error {
	leaf, idx, err := w.catFind(key)
	if err != nil {
		return err
	}
	if idx < 0 {
		return fmt.Errorf("要改的 catalog 记录不存在")
	}
	leaf.node.recs[idx].val = append([]byte(nil), val...)
	if _, err := leaf.node.rebuild(); err != nil {
		return err
	}
	return w.putNode(leaf.node)
}

// catDelete 从 catalog 里删一条记录。
func (w *wEngine) catDelete(key []byte) error {
	leaf, idx, err := w.catFind(key)
	if err != nil {
		return err
	}
	if idx < 0 {
		return fmt.Errorf("要删的 catalog 记录不存在")
	}
	n := leaf.node
	if len(n.recs) <= 1 {
		return fmt.Errorf("目标叶子只剩一条记录，删除会导致空节点，拒绝执行")
	}
	n.recs = append(n.recs[:idx], n.recs[idx+1:]...)
	if _, err := n.rebuild(); err != nil {
		return err
	}
	if err := w.putNode(n); err != nil {
		return err
	}
	// 删掉的是叶子的第一条记录：父节点里拿它当分隔键，必须跟着改。
	if idx == 0 && len(leaf.path) > 0 {
		if err := w.fixSeparator(leaf, n.recs[0].key); err != nil {
			return err
		}
	}
	return nil
}

// fixSeparator 把父节点里指向某叶子的分隔键换成新的首键。
func (w *wEngine) fixSeparator(leaf *catLeaf, newKey []byte) error {
	depth := len(leaf.path) - 1
	parentP := leaf.path[depth]
	pn, err := w.getNode(parentP, 0, 0)
	if err != nil {
		return err
	}
	i := leaf.idxs[depth]
	if i >= len(pn.recs) {
		return fmt.Errorf("父节点下标越界")
	}
	pn.recs[i].key = append([]byte(nil), newKey...)
	if _, err := pn.rebuild(); err != nil {
		return err
	}
	if err := w.putNode(pn); err != nil {
		return err
	}
	// 改的是父节点的第一条，就得继续往上改祖父。
	if i == 0 && depth > 0 {
		up := &catLeaf{node: pn, path: leaf.path[:depth], idxs: leaf.idxs[:depth]}
		return w.fixSeparator(up, newKey)
	}
	return nil
}

// ---------------------------------------------------------------------------
// extentref 树（物理树，key 定长 8 字节）
// ---------------------------------------------------------------------------

func (w *wEngine) extRoot() (uint64, error) {
	return uint64(w.v.sb.ExtentrefTreeOid), nil
}

func (w *wEngine) extFindLeaf(key []byte) (*catLeaf, error) {
	rootP, err := w.extRoot()
	if err != nil {
		return nil, err
	}
	leaf := &catLeaf{}
	cur := rootP
	for depth := 0; depth < 16; depth++ {
		n, err := w.getNode(cur, 0, 0)
		if err != nil {
			return nil, err
		}
		if n.flags&btnodeLeaf != 0 || n.level == 0 {
			leaf.node = n
			return leaf, nil
		}
		idx := 0
		for i := 0; i < len(n.recs); i++ {
			if cmpExtrefKey(n.recs[i].key, key) <= 0 {
				idx = i
			} else {
				break
			}
		}
		if len(n.recs) == 0 || len(n.recs[idx].val) < 8 {
			return nil, fmt.Errorf("extentref 内部节点损坏")
		}
		leaf.path = append(leaf.path, cur)
		leaf.idxs = append(leaf.idxs, idx)
		cur = le64(n.recs[idx].val, 0)
	}
	return nil, fmt.Errorf("extentref 树层次过深")
}

func (w *wEngine) extInsert(key, val []byte) error {
	leaf, err := w.extFindLeaf(key)
	if err != nil {
		return err
	}
	n := leaf.node
	pos := len(n.recs)
	for i, r := range n.recs {
		c := cmpExtrefKey(r.key, key)
		if c == 0 {
			return fmt.Errorf("extentref 里已存在同一块号")
		}
		if c > 0 {
			pos = i
			break
		}
	}
	n.recs = append(n.recs, wrec{})
	copy(n.recs[pos+1:], n.recs[pos:])
	n.recs[pos] = wrec{key: append([]byte(nil), key...), val: append([]byte(nil), val...)}
	if _, err := n.rebuild(); err != nil {
		return err
	}
	return w.putNode(n)
}

func (w *wEngine) extDelete(key []byte) error {
	leaf, err := w.extFindLeaf(key)
	if err != nil {
		return err
	}
	n := leaf.node
	idx := -1
	for i, r := range n.recs {
		if cmpExtrefKey(r.key, key) == 0 {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("要删的 extentref 记录不存在")
	}
	if len(n.recs) <= 1 && n.flags&btnodeRoot == 0 {
		return fmt.Errorf("extentref 叶子只剩一条记录，拒绝删除（会让非根节点变空）")
	}
	n.recs = append(n.recs[:idx], n.recs[idx+1:]...)
	if _, err := n.rebuild(); err != nil {
		return err
	}
	if err := w.putNode(n); err != nil {
		return err
	}
	if idx == 0 && len(leaf.path) > 0 {
		depth := len(leaf.path) - 1
		pn, err := w.getNode(leaf.path[depth], 0, 0)
		if err != nil {
			return err
		}
		i := leaf.idxs[depth]
		if i >= len(pn.recs) {
			return fmt.Errorf("extentref 父节点下标越界")
		}
		pn.recs[i].key = append([]byte(nil), n.recs[0].key...)
		if _, err := pn.rebuild(); err != nil {
			return err
		}
		if err := w.putNode(pn); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 空间分配
// ---------------------------------------------------------------------------

func bitSet(bm []byte, i uint64) bool { return bm[i/8]&(1<<(i%8)) != 0 }
func bitSetOn(bm []byte, i uint64)    { bm[i/8] |= 1 << (i % 8) }
func bitSetOff(bm []byte, i uint64)   { bm[i/8] &^= 1 << (i % 8) }

// allocBlocks 申请 n 个连续块，返回起始物理块号。
func (w *wEngine) allocBlocks(n uint64) (uint64, error) {
	if n == 0 {
		return 0, nil
	}
	for _, c := range w.chunks {
		bm := c.bmap
		total := uint64(c.count)
		if uint64(len(bm))*8 < total {
			continue
		}
		var run uint64
		for i := uint64(0); i < total; i++ {
			if bitSet(bm, i) {
				run = 0
				continue
			}
			run++
			if run == n {
				start := i + 1 - n
				for j := start; j <= i; j++ {
					bitSetOn(bm, j)
				}
				c.bmap = bm
				w.bitmaps[c.bmapAddr] = bm
				w.allocCount += n
				return c.addr + start, nil
			}
		}
	}
	return 0, errNoSpace
}

// adjustVsbBlocks 调整卷超级块里的 fs_alloc_count（apfsck 会拿它跟实际占用块数比对）。
func (w *wEngine) adjustVsbBlocks(delta int64) {
	cur := le64(w.vsbRaw, 0x58)
	if delta >= 0 {
		put64(w.vsbRaw, 0x58, cur+uint64(delta))
		return
	}
	d := uint64(-delta)
	if cur > d {
		put64(w.vsbRaw, 0x58, cur-d)
	}
}

// freeBlocks 把 paddr 起的 n 块还给空间管理器（清位图；计数在 flushSpaceman 里重算）。
func (w *wEngine) freeBlocks(paddr, n uint64) error {
	for _, c := range w.chunks {
		if paddr < c.addr || paddr+n > c.addr+uint64(c.count) {
			continue
		}
		for i := uint64(0); i < n; i++ {
			off := paddr - c.addr + i
			if off >= uint64(c.count) {
				return fmt.Errorf("要释放的块 %d 不在这个 chunk 范围里", paddr+i)
			}
			bitSetOff(c.bmap, off)
		}
		w.bitmaps[c.bmapAddr] = c.bmap
		if w.allocCount >= n {
			w.allocCount -= n
		} else {
			w.allocCount = 0
		}
		return nil
	}
	return fmt.Errorf("要释放的块 %d 不在任何 chunk 里", paddr)
}

// writeData 把 data 写到 paddr 开始的连续块里。
func (w *wEngine) writeData(paddr uint64, data []byte) error {
	for off := 0; off < len(data); off += w.bs {
		end := off + w.bs
		if end > len(data) {
			end = len(data)
		}
		buf := make([]byte, w.bs)
		copy(buf, data[off:end])
		if err := w.d.stage(paddr+uint64(off/w.bs), buf); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 提交：位图/计数回写 → 新检查点
// ---------------------------------------------------------------------------

// flushSpaceman 把 chunk 位图、chunk 空闲计数、空间管理器计数写回去。
func (w *wEngine) flushSpaceman() error {
	if len(w.bitmaps) == 0 {
		return nil // 一个位都没动，别去碰空间管理器
	}
	sm := w.smRaw
	// chunk 位图
	for _, c := range w.chunks {
		if bm, ok := w.bitmaps[c.bmapAddr]; ok {
			if err := w.d.stage(c.bmapAddr, bm); err != nil {
				return err
			}
		}
	}
	// chunk 信息块里的 ci_free_count
	for _, c := range w.chunks {
		if c.ciBlock == 0 {
			continue
		}
		cib, err := w.readBlock(c.ciBlock)
		if err != nil {
			return err
		}
		p := 0x28 + c.ciIndex*32 + 20
		free := uint32(0)
		for i := uint64(0); i < uint64(c.count); i++ {
			if !bitSet(c.bmap, i) {
				free++
			}
		}
		put32(cib, p, free)
		apfsSetCksum(cib)
		if err := w.d.stage(c.ciBlock, cib); err != nil {
			return err
		}
	}
	// 空间管理器的总空闲数
	var totalFree uint64
	for _, c := range w.chunks {
		for i := uint64(0); i < uint64(c.count); i++ {
			if !bitSet(c.bmap, i) {
				totalFree++
			}
		}
	}
	put64(sm, 0x30+24, totalFree)
	apfsSetCksum(sm)
	if err := w.d.stageMulti(w.smPaddr, sm); err != nil {
		return err
	}
	return nil
}

// refreshInfo 重算某棵树的根节点页脚（记录数、节点数、最长键/值）。
// apfsck 会严格比对 key_count 与 node_count，改了树就必须重算。
func (w *wEngine) refreshInfo(rootP uint64, virtual bool) error {
	var nodes, keys, maxKey, maxVal int
	var walk func(p uint64, depth int) error
	walk = func(p uint64, depth int) error {
		if depth > 16 {
			return fmt.Errorf("树过深")
		}
		n, err := w.getNode(p, 0, 0)
		if err != nil {
			return err
		}
		nodes++
		if n.level == 0 || n.flags&btnodeLeaf != 0 {
			keys += len(n.recs)
			for _, r := range n.recs {
				if len(r.key) > maxKey {
					maxKey = len(r.key)
				}
				if len(r.val) > maxVal {
					maxVal = len(r.val)
				}
			}
			return nil
		}
		for _, r := range n.recs {
			if len(r.val) < 8 {
				return fmt.Errorf("内部节点损坏")
			}
			child := le64(r.val, 0)
			if virtual {
				// catalog 的子指针是「虚拟对象号」，要过一遍对象映射才拿得到块号
				p, err := w.paddrOf(child)
				if err != nil {
					return err
				}
				child = p
			}
			if err := walk(child, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(rootP, 0); err != nil {
		return err
	}
	n, err := w.getNode(rootP, 0, 0)
	if err != nil {
		return err
	}
	if n.flags&btnodeRoot == 0 {
		return fmt.Errorf("这棵树没有根节点页脚")
	}
	info := n.raw[len(n.raw)-btInfoSize:]
	if n.flags&btnodeFixedKV != 0 { // 定长树（对象映射、空闲队列）不归我们改
		return nil
	}
	put32(info, 16, uint32(maxKey))
	put32(info, 20, uint32(maxVal))
	put64(info, 24, uint64(keys))
	put64(info, 32, uint64(nodes))
	return w.putNode(n)
}

// commit 落盘：所有改动 + 新检查点。
func (w *wEngine) commit() error {
	if err := w.flushSpaceman(); err != nil {
		return err
	}
	if catRoot, err := w.paddrOf(uint64(w.v.sb.RootTreeOid)); err == nil {
		if err := w.refreshInfo(catRoot, true); err != nil {
			return err
		}
	}
	if extRoot, err := w.extRoot(); err == nil {
		if err := w.refreshInfo(extRoot, false); err != nil {
			return err
		}
	}
	// 暂存的树节点写回
	for paddr, n := range w.staged {
		raw, err := n.rebuild()
		if err != nil {
			return err
		}
		if err := w.d.stage(paddr, raw); err != nil {
			return err
		}
	}
	// 卷超级块（计数改了，校验和要重算）
	apfsSetCksum(w.vsbRaw)
	if err := w.d.stage(w.vsbPaddr, w.vsbRaw); err != nil {
		return err
	}
	// 临时对象（spaceman / reaper / 各空闲队列根）换到新事务号
	newXid := w.xid + 1
	for _, m := range w.ephMaps {
		if m.typ&objFlagEphemeral == 0 {
			continue
		}
		n := int(m.size) / w.bs
		if n <= 0 {
			n = 1
		}
		buf := make([]byte, n*w.bs)
		for i := 0; i < n; i++ {
			b, err := w.readBlock(m.paddr + uint64(i))
			if err != nil {
				return err
			}
			copy(buf[i*w.bs:], b)
		}
		put64(buf, 0x10, newXid)
		apfsSetCksum(buf)
		if err := w.d.stageMulti(m.paddr, buf); err != nil {
			return err
		}
	}
	// 新检查点：map 块 + 超级块，放在 desc_next
	mapBlock := w.descBase + uint64(w.descNext)
	sbBlock := w.descBase + uint64((w.descNext+1)%w.descBlocks)
	newMap, err := w.buildMapBlock(mapBlock, newXid)
	if err != nil {
		return err
	}
	newSB := make([]byte, w.bs)
	copy(newSB, w.nxRaw)
	put64(newSB, 0x10, newXid)
	put32(newSB, 0x88, w.descNext)                  // desc_index
	put32(newSB, 0x80, (w.descNext+2)%w.descBlocks) // desc_next
	put32(newSB, 0x8c, 2)                           // desc_len
	put64(newSB, 0x60, newXid+1)                    // next_xid
	apfsSetCksum(newSB)
	if err := w.d.stage(mapBlock, newMap); err != nil {
		return err
	}
	if err := w.d.stage(sbBlock, newSB); err != nil {
		return err
	}
	// 块 0 的副本必须与检查点超级块逐字节一致（校验和可以不同，这里直接一致）
	b0 := make([]byte, w.bs)
	copy(b0, newSB)
	if err := w.d.stage(0, b0); err != nil {
		return err
	}
	w.nxRaw = newSB
	w.xid = newXid
	// 最后写检查点超级块与块 0
	return w.d.commit([]uint64{sbBlock, 0})
}

func (w *wEngine) buildMapBlock(paddr uint64, xid uint64) ([]byte, error) {
	src, err := w.readBlock(w.mapPaddrs[len(w.mapPaddrs)-1])
	if err != nil {
		return nil, err
	}
	out := make([]byte, w.bs)
	copy(out, src)
	put64(out, 0x08, paddr) // o_oid：物理对象号就是自己的块号
	put64(out, 0x10, xid)
	apfsSetCksum(out)
	return out, nil
}

var errRefuse = errors.New("操作被安全守卫拒绝")
