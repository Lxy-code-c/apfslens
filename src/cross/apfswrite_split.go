package main

// B 树节点分裂（catalog 与对象映射两棵树）。
//
// 背景：APFS 目录树（catalog）在 mkapfs 造出来的小卷上往往只有「一个根叶子」，
// 里面的基线记录（卷描述、根目录、快照信息……）把节点塞到只剩几十字节。原来的写入
// 路径遇到「节点放不下」直接报错，于是小卷里只能再建十来个文件。
//
// 这个文件补上两种分裂：
//   - catalog（虚拟树、变长键值）：根叶子放不下时切成两个叶子 + 建一个新根（二级树）；
//   - 对象映射树（物理树、定长键值）：根叶子放不下时同样切两片 + 建新根。
//
// 两条硬约束：
//   1. catalog 的新节点是虚拟对象，对象号从卷超级块的 apfs_next_obj_id 取，
//      并且必须写进对象映射，否则下一次事务就找不到它们；
//   2. 只对「根就是叶子」的浅树做分裂。层级更深的树要沿父链递归分裂，
//      这里明确拒绝，不冒险写坏父节点。

import (
	"fmt"
	"sort"

	"github.com/blacktop/go-apfs/types"
)

const (
	oidMinVirtual  = 1024 + 1 // 0..1023 是 APFS 保留对象号
	omapValDeleted = 0x00000001
)

// allocOids 从卷超级块里取 n 个连续对象号，并把 next_obj_id 往后推。
func (w *wEngine) allocOids(n uint64) (uint64, error) {
	id := le64(w.vsbRaw, 0xb0)
	// APFS 把 0..1023 当保留对象号；树节点要进对象映射，apfsck 会查这一条
	if id < oidMinVirtual {
		id = oidMinVirtual
	}
	// 也不能撞上已经登记过的对象号（卷的 catalog 根常常就在 1025~1030 这一带）
	// 已经登记过的对象号一律不再复用（哪怕那条记录被标成删除），
	// 否则同一个 oid 在同一事务里出现两个版本的记录会把对象映射搞坏。
	maxOid := uint64(0)
	for _, r := range w.omapIdx {
		if r.oid > maxOid {
			maxOid = r.oid
		}
	}
	if id <= maxOid {
		id = maxOid + 1
	}
	if id < 16 {
		return 0, fmt.Errorf("卷的下一个对象号异常（%d）", id)
	}
	put64(w.vsbRaw, 0xb0, id+n)
	return id, nil
}

// newTreeNode 造一个还没写下去的新树节点（对象头照抄模板，只换 oid/xid/flags/level）。
func (w *wEngine) newTreeNode(paddr, oid uint64, level, flags uint16, recs []wrec, template []byte, footer []byte, xid uint64, subtype uint32) (*wnode, error) {
	raw := make([]byte, w.bs)
	if len(template) < 0x20 {
		return nil, fmt.Errorf("节点模板太短")
	}
	copy(raw[:0x20], template[:0x20])
	put64(raw, 0x08, oid)
	put64(raw, 0x10, xid)
	// o_type：根节点是 btree(2)，子节点是 btree_node(3)；subtype 指明是哪棵树
	typ := uint32(objTypeBtreeNd)
	if flags&btnodeRoot != 0 {
		typ = objTypeBtree
	}
	put32(raw, 0x18, typ)
	put32(raw, 0x1c, subtype)
	put16(raw, 0x20, flags)
	put16(raw, 0x22, level)
	if flags&btnodeRoot != 0 {
		if len(footer) != btInfoSize {
			return nil, fmt.Errorf("根节点的树信息页脚长度不对（%d）", len(footer))
		}
		copy(raw[len(raw)-btInfoSize:], footer)
	}
	n := &wnode{paddr: paddr, raw: raw, bs: w.bs, flags: flags, level: level, recs: recs}
	// 定长树（对象映射）的 TOC 是整张预分配的：长度必须等于 apfsck 算出来的那个固定值，
	// 不能按记录数缩，否则会被判成 not sane。
	if flags&btnodeFixedKV != 0 {
		n.tocLen = w.fixedTocLen(flags&btnodeLeaf != 0)
	}
	if _, err := n.rebuild(); err != nil {
		return nil, err
	}
	return n, nil
}

// fixedTocLen 定长树预分配 TOC 的长度：apfsck 用 (块大小-节点头)/(key+value+4) 取整再乘 4。
func (w *wEngine) fixedTocLen(leaf bool) int {
	val := 8
	if leaf {
		val = 16
	}
	space := w.bs - btnHdrSize
	count := space / (16 + val + kvoffSize)
	return count * kvoffSize
}

// halfSplit 找一个切点，让前半和后半都放得下；优先最接近对半的位置。
func halfSplit(recs []wrec, fits func([]wrec) bool) (int, bool) {
	mid := len(recs) / 2
	for d := 0; d < len(recs); d++ {
		for _, i := range []int{mid - d, mid + d} {
			if i <= 0 || i >= len(recs) {
				continue
			}
			if fits(recs[:i]) && fits(recs[i:]) {
				return i, true
			}
		}
	}
	return 0, false
}

// ---------------------------------------------------------------- catalog

// catLeafFits 试算这些记录能不能塞进一个非根叶子。
func (w *wEngine) catLeafFits(recs []wrec) bool {
	n := &wnode{paddr: 0, raw: make([]byte, w.bs), bs: w.bs, flags: btnodeLeaf, recs: recs}
	_, err := n.rebuild()
	return err == nil
}

// catSplitRootLeaf 把满的 catalog 根叶子切成两片，再建一个新根（level 1）。
func (w *wEngine) catSplitRootLeaf(full *wnode, all []wrec) error {
	if full.flags&btnodeRoot == 0 || full.level != 0 {
		return errDeepSplit(full.paddr)
	}
	i, ok := halfSplit(all, w.catLeafFits)
	if !ok {
		return fmt.Errorf("节点剩余空间不足，且没有可行的切点（单条记录太长）")
	}
	newXid := w.xid + 1

	oidBase, err := w.allocOids(3)
	if err != nil {
		return err
	}
	pA, err := w.allocBlocks(1)
	if err != nil {
		return fmt.Errorf("分裂需要新块：%w", err)
	}
	pB, err := w.allocBlocks(1)
	if err != nil {
		return fmt.Errorf("分裂需要新块：%w", err)
	}
	pR, err := w.allocBlocks(1)
	if err != nil {
		return fmt.Errorf("分裂需要新块：%w", err)
	}

	w.adjustVsbBlocks(3)
	old := full.raw
	na, err := w.newTreeNode(pA, oidBase, 0, btnodeLeaf, append([]wrec(nil), all[:i]...), old, nil, newXid, objTypeFSTree)
	if err != nil {
		return fmt.Errorf("建左叶子失败：%w", err)
	}
	nb, err := w.newTreeNode(pB, oidBase+1, 0, btnodeLeaf, append([]wrec(nil), all[i:]...), old, nil, newXid, objTypeFSTree)
	if err != nil {
		return fmt.Errorf("建右叶子失败：%w", err)
	}
	rootRecs := []wrec{
		{key: append([]byte(nil), na.recs[0].key...), val: put64b(oidBase)},
		{key: append([]byte(nil), nb.recs[0].key...), val: put64b(oidBase + 1)},
	}
	nr, err := w.newTreeNode(pR, oidBase+2, 1, btnodeRoot, rootRecs, old, old[len(old)-btInfoSize:], newXid, objTypeFSTree)
	if err != nil {
		return fmt.Errorf("建新根失败：%w", err)
	}

	// 三个新节点都是虚拟对象，必须登记进对象映射
	if err := w.omapInsertMany([]omapRec{
		{oid: oidBase, xid: newXid, paddr: pA},
		{oid: oidBase + 1, xid: newXid, paddr: pB},
		{oid: oidBase + 2, xid: newXid, paddr: pR},
	}, newXid); err != nil {
		return err
	}

	for _, n := range []*wnode{na, nb, nr} {
		if err := w.putNode(n); err != nil {
			return err
		}
	}
	// 旧根没人引用了：把它的对象映射记录标成「已删除」，块也还给空间管理器，
	// 否则 apfsck 会报 Leaked omap record / 块被占用却没被引用。
	oldOid := le64(old, 0x08)
	if oldOid != 0 {
		if err := w.omapMarkDeleted(oldOid, newXid); err != nil {
			return err
		}
	}
	if err := w.freeBlocks(full.paddr, 1); err != nil {
		return err
	}
	w.adjustVsbBlocks(-1)
	// 换根：卷超级块里的 root_tree_oid
	put64(w.vsbRaw, 0x88, oidBase+2)
	w.v.sb.RootTreeOid = types.OidT(oidBase + 2)
	w.warnings = append(w.warnings, fmt.Sprintf("catalog 根节点已分裂：新根 %d，两个叶子 %d / %d", oidBase+2, oidBase, oidBase+1))
	return nil
}

// ---------------------------------------------------------------- catalog 逐层分裂

// catFrame 描述从根到叶的一层节点。
type catFrame struct {
	paddr uint64
	oid   uint64
	level uint16
	flags uint16
	raw   []byte
	recs  []wrec
	idx   int // 在父节点里的记录下标（根用 -1）
}

// varFits 判断这些记录能不能放进指定类型的节点（flag 含 root 时要算页脚）。
func (w *wEngine) varFits(recs []wrec, level uint16, root bool) bool {
	flags := uint16(0)
	if level == 0 {
		flags |= btnodeLeaf
	}
	if root {
		flags |= btnodeRoot
	}
	n := &wnode{paddr: 0, raw: make([]byte, w.bs), bs: w.bs, flags: flags, level: level, recs: recs}
	_, err := n.rebuild()
	return err == nil
}

// writeVarNode 把一组记录写成一个节点（新块或原地覆盖），返回暂存好的节点。
func (w *wEngine) writeVarNode(f catFrame, paddr, oid uint64, level, flags uint16, recs []wrec, footerFrom []byte, xid uint64) (*wnode, error) {
	raw := make([]byte, w.bs)
	copy(raw[:0x20], f.raw[:0x20])
	typ := uint32(objTypeBtreeNd)
	if flags&btnodeRoot != 0 {
		typ = objTypeBtree
	}
	put64(raw, 0x08, oid)
	put64(raw, 0x10, xid)
	put32(raw, 0x18, typ)
	put32(raw, 0x1c, objTypeFSTree)
	put16(raw, 0x20, flags)
	put16(raw, 0x22, level)
	if flags&btnodeRoot != 0 && len(footerFrom) >= btInfoSize {
		copy(raw[len(raw)-btInfoSize:], footerFrom[len(footerFrom)-btInfoSize:])
	}
	n := &wnode{paddr: paddr, raw: raw, bs: w.bs, flags: flags, level: level, recs: recs}
	if _, err := n.rebuild(); err != nil {
		return nil, err
	}
	return n, nil
}

// allocVarNode 新开一个节点：分配块与对象号，登记进对象映射，返回暂存好的节点。
func (w *wEngine) allocVarNode(f catFrame, level, flags uint16, recs []wrec, footerFrom []byte, xid uint64) (*wnode, error) {
	p, err := w.allocBlocks(1)
	if err != nil {
		return nil, fmt.Errorf("分裂需要新块：%w", err)
	}
	w.adjustVsbBlocks(1)
	oid, err := w.allocOids(1)
	if err != nil {
		return nil, err
	}
	n, err := w.writeVarNode(f, p, oid, level, flags, recs, footerFrom, xid)
	if err != nil {
		return nil, err
	}
	if err := w.omapInsertMany([]omapRec{{oid: oid, xid: xid, paddr: p}}, xid); err != nil {
		return nil, err
	}
	return n, nil
}

// retireNode 把被替换掉的旧节点退役：映射标删除、块还给空间管理器。
// 绝不原地改写旧节点：块里的 o_xid 一旦变了，对象映射里那条老键就对不上。
func (w *wEngine) retireNode(oid, paddr uint64, xid uint64) error {
	if oid != 0 {
		if err := w.omapMarkDeleted(oid, xid); err != nil {
			return err
		}
	}
	if err := w.freeBlocks(paddr, 1); err != nil {
		return err
	}
	w.adjustVsbBlocks(-1)
	return nil
}

// catInsertSplit 处理「叶子放不下」：从叶子往上逐层分裂，必要时给根再加一层。
func (w *wEngine) catInsertSplit(leaf *catLeaf, newRecs []wrec) error {
	newXid := w.xid + 1

	frames := make([]catFrame, 0, len(leaf.path)+1)
	for i, p := range leaf.path {
		raw, err := w.readBlockStaged(p)
		if err != nil {
			return err
		}
		n, err := parseWNode(p, raw, 0, 0)
		if err != nil {
			return err
		}
		frames = append(frames, catFrame{
			paddr: p, oid: le64(raw, 0x08), level: n.level, flags: n.flags, raw: raw, recs: n.recs, idx: leaf.idxs[i],
		})
	}
	frames = append(frames, catFrame{
		paddr: leaf.node.paddr, oid: le64(leaf.node.raw, 0x08), level: leaf.node.level,
		flags: leaf.node.flags, raw: leaf.node.raw, recs: newRecs, idx: -1,
	})

	up := newRecs
	for i := len(frames) - 1; i >= 0; i-- {
		f := frames[i]
		isRoot := f.flags&btnodeRoot != 0
		// 左半留在原块（原来是不是根就按原来的 flag 算），右半是新节点
		i1, ok := halfSplit(up, func(rs []wrec) bool {
			return w.varFits(rs, f.level, isRoot)
		})
		if !ok {
			// 根节点不够放页脚时退一步：先按非根试，再决定
			i2, ok2 := halfSplit(up, func(rs []wrec) bool { return w.varFits(rs, f.level, false) })
			if !ok2 {
				return fmt.Errorf("节点 %d 已满，且找不到能同时放下的切点", f.paddr)
			}
			i1 = i2
		}
		leftRecs := append([]wrec(nil), up[:i1]...)
		rightRecs := append([]wrec(nil), up[i1:]...)
		if len(leftRecs) == 0 || len(rightRecs) == 0 {
			return fmt.Errorf("节点 %d 的分裂点异常", f.paddr)
		}

		// 右半：新块 + 新对象号 + 对象映射登记
		nr, err := w.allocVarNode(f, f.level, f.flags&^btnodeRoot, rightRecs, nil, newXid)
		if err != nil {
			return fmt.Errorf("写新右节点失败：%w", err)
		}
		oidR := le64(nr.raw, 0x08)

		if isRoot {
			nl, err := w.allocVarNode(f, f.level, f.flags&^btnodeRoot, leftRecs, nil, newXid)
			if err != nil {
				return fmt.Errorf("写左子节点失败：%w", err)
			}
			oidL := le64(nl.raw, 0x08)
			rootRecs := []wrec{
				{key: append([]byte(nil), leftRecs[0].key...), val: put64b(oidL)},
				{key: append([]byte(nil), rightRecs[0].key...), val: put64b(oidR)},
			}
			nrt, err := w.allocVarNode(f, f.level+1, btnodeRoot, rootRecs, f.raw, newXid)
			if err != nil {
				return fmt.Errorf("写新根失败：%w", err)
			}
			for _, n := range []*wnode{nl, nr, nrt} {
				if err := w.putNode(n); err != nil {
					return err
				}
			}
			if err := w.retireNode(f.oid, f.paddr, newXid); err != nil {
				return err
			}
			oidRt := le64(nrt.raw, 0x08)
			put64(w.vsbRaw, 0x88, oidRt)
			w.v.sb.RootTreeOid = types.OidT(oidRt)
			w.warnings = append(w.warnings, fmt.Sprintf("catalog 树加深一层：新根 %d（层 %d），右子 %d", oidRt, f.level+1, oidR))
			return nil
		}

		// 非根：左半另开新块（不改写旧块），右半的首页键插进父节点
		nl, err := w.allocVarNode(f, f.level, f.flags, leftRecs, nil, newXid)
		if err != nil {
			return fmt.Errorf("写左半节点失败：%w", err)
		}
		oidL := le64(nl.raw, 0x08)
		if err := w.putNode(nl); err != nil {
			return err
		}
		if err := w.putNode(nr); err != nil {
			return err
		}
		if err := w.retireNode(f.oid, f.paddr, newXid); err != nil {
			return err
		}

		parent := &frames[i-1]
		// 父节点里指向老节点的那一条换成新的左半节点（对象号换成新的，键是左半首页键）
		if parent.idx >= 0 && parent.idx < len(parent.recs) {
			parent.recs[parent.idx] = wrec{key: append([]byte(nil), leftRecs[0].key...), val: put64b(oidL)}
		}
		// 被切开节点在父节点里的下标记在父框架的 idx 上（叶子自身 idx 是 -1 哨兵）
		pos := parent.idx + 1
		if pos < 0 {
			pos = 0
		}
		if pos > len(parent.recs) {
			pos = len(parent.recs)
		}
		parent.recs = append(parent.recs, wrec{})
		copy(parent.recs[pos+1:], parent.recs[pos:])
		parent.recs[pos] = wrec{key: append([]byte(nil), rightRecs[0].key...), val: put64b(oidR)}
		// 父放得下就到此为止，放不下继续往上分
		if w.varFits(parent.recs, parent.level, parent.flags&btnodeRoot != 0) {
			// 原地改写老块时沿用块里原有的事务号：对象映射那条记录还是旧的，
			// 提 xid 会被判「transaction id in omap key doesn't match block」。
			pn, err := w.writeVarNode(*parent, parent.paddr, parent.oid, parent.level, parent.flags, parent.recs, parent.raw, le64(parent.raw, 0x10))
			if err != nil {
				return fmt.Errorf("写父节点失败：%w", err)
			}
			return w.putNode(pn)
		}
		up = parent.recs
	}
	return fmt.Errorf("分裂没有收敛")
}

// ---------------------------------------------------------------- 对象映射

func omapVal(paddr uint64) []byte {
	v := make([]byte, 16)
	put64(v, 8, paddr)
	return v
}

func omapKey(oid, xid uint64) []byte {
	k := make([]byte, 16)
	put64(k, 0, oid)
	put64(k, 8, xid)
	return k
}

func cmpOmapKey(a, b []byte) int {
	if len(a) < 16 || len(b) < 16 {
		return 0
	}
	if ao, bo := le64(a, 0), le64(b, 0); ao != bo {
		if ao < bo {
			return -1
		}
		return 1
	}
	if ax, bx := le64(a, 8), le64(b, 8); ax != bx {
		if ax < bx {
			return -1
		}
		return 1
	}
	return 0
}

// omapRoot 读出对象映射对象块与它的根节点物理块号。
func (w *wEngine) omapRoot() (uint64, []byte, error) {
	raw, err := w.readBlock(uint64(w.v.sb.OmapOid))
	if err != nil {
		return 0, nil, err
	}
	if le32(raw, 0x18)&0xffff != objTypeOmap {
		return 0, nil, fmt.Errorf("卷对象映射对象类型不对")
	}
	root := le64(raw, 0x30)
	if root == 0 {
		return 0, nil, fmt.Errorf("卷对象映射没有根节点")
	}
	return root, raw, nil
}

// omapInsertMany 把若干 (oid,xid)→paddr 登记进对象映射树。
func (w *wEngine) omapInsertMany(recs []omapRec, newXid uint64) error {
	sort.Slice(recs, func(i, j int) bool {
		return cmpOmapKey(omapKey(recs[i].oid, recs[i].xid), omapKey(recs[j].oid, recs[j].xid)) < 0
	})
	for _, r := range recs {
		if err := w.omapInsertOne(r, newXid, 0); err != nil {
			return err
		}
	}
	return nil
}

func (w *wEngine) omapInsertOne(rec omapRec, newXid uint64, attempt int) error {
	val := omapVal(rec.paddr)
	if rec.flags&omapValDeleted != 0 {
		val = make([]byte, 16)
		put32(val, 0, omapValDeleted)
	}
	if attempt > 4 {
		return fmt.Errorf("对象映射连续分裂失败，放弃")
	}
	rootP, objRaw, err := w.omapRoot()
	if err != nil {
		return err
	}
	cur := rootP
	for depth := 0; depth < 12; depth++ {
		raw, err := w.readBlockStaged(cur)
		if err != nil {
			return err
		}
		lvl := le16(raw, 0x22)
		valLen := 8
		if lvl == 0 {
			valLen = 16
		}
		n, err := parseWNode(cur, raw, 16, valLen)
		if err != nil {
			return err
		}
		if lvl > 0 {
			k := omapKey(rec.oid, rec.xid)
			idx := 0
			for j := 0; j < len(n.recs); j++ {
				if cmpOmapKey(n.recs[j].key, k) <= 0 {
					idx = j
				} else {
					break
				}
			}
			if len(n.recs[idx].val) < 8 {
				return fmt.Errorf("对象映射内部节点子指针损坏")
			}
			cur = le64(n.recs[idx].val, 0)
			continue
		}
		// 叶子：插进去
		k := omapKey(rec.oid, rec.xid)
		pos := len(n.recs)
		for j := 0; j < len(n.recs); j++ {
			c := cmpOmapKey(n.recs[j].key, k)
			if c == 0 {
				return fmt.Errorf("对象映射里已有相同键")
			}
			if c > 0 {
				pos = j
				break
			}
		}
		n.recs = append(n.recs, wrec{})
		copy(n.recs[pos+1:], n.recs[pos:])
		n.recs[pos] = wrec{key: k, val: val}
		n.tocLen = w.fixedTocLen(n.flags&btnodeLeaf != 0)
		// 节点的 o_xid 不能比它里面的键还旧（apfsck：node xid is older than key xid）
		put64(n.raw, 0x10, newXid)
		if _, err := n.rebuild(); err != nil {
			if n.flags&btnodeRoot == 0 {
				return fmt.Errorf("对象映射叶子放不下，且它不是根（暂不支持深层分裂）")
			}
			if err := w.omapSplitRootLeaf(rootP, objRaw, n.recs, newXid); err != nil {
				return err
			}
			return w.omapInsertOne(rec, newXid, attempt+1)
		}
		if err := w.refreshFixedInfo(n, 1, 16, 16); err != nil {
			return err
		}
		if err := w.putNode(n); err != nil {
			return err
		}
		// 内存索引也要跟上：commit 里的 refreshInfo 还要靠它把新对象号换成块号
		w.omapIdx = append(w.omapIdx, omapRec{oid: rec.oid, xid: rec.xid, paddr: rec.paddr})
		sort.Slice(w.omapIdx, func(i, j int) bool {
			if w.omapIdx[i].oid != w.omapIdx[j].oid {
				return w.omapIdx[i].oid < w.omapIdx[j].oid
			}
			return w.omapIdx[i].xid < w.omapIdx[j].xid
		})
		return nil
	}
	return fmt.Errorf("对象映射树过深")
}

// omapMarkDeleted 把某个对象号最新的那条映射就地标成「已删除」。
// apfsck 的口径：没人引用、又没标删除的历史记录要被当成泄漏去读它指向的块，
// 所以旧根一旦被换掉，必须把它自己的映射记录标删除、并把它占的块还回去。
func (w *wEngine) omapMarkDeleted(oid uint64, newXid uint64) error {
	// 先找出这个对象号现役的那条记录（xid 最大的那条）
	xid := uint64(0)
	for _, r := range w.omapIdx {
		if r.oid == oid && r.xid > xid {
			xid = r.xid
		}
	}
	if xid == 0 {
		return fmt.Errorf("对象 %d 没有映射记录", oid)
	}
	rootP, _, err := w.omapRoot()
	if err != nil {
		return err
	}
	cur := rootP
	for depth := 0; depth < 12; depth++ {
		raw, err := w.readBlockStaged(cur)
		if err != nil {
			return err
		}
		lvl := le16(raw, 0x22)
		valLen := 8
		if lvl == 0 {
			valLen = 16
		}
		n, err := parseWNode(cur, raw, 16, valLen)
		if err != nil {
			return err
		}
		if lvl > 0 {
			k := omapKey(oid, xid)
			idx := 0
			for j := 0; j < len(n.recs); j++ {
				if cmpOmapKey(n.recs[j].key, k) <= 0 {
					idx = j
				} else {
					break
				}
			}
			if len(n.recs[idx].val) < 8 {
				return fmt.Errorf("对象映射内部节点子指针损坏")
			}
			cur = le64(n.recs[idx].val, 0)
			continue
		}
		for j := range n.recs {
			if cmpOmapKey(n.recs[j].key, omapKey(oid, xid)) != 0 {
				continue
			}
			val := make([]byte, 16)
			put32(val, 0, omapValDeleted)
			n.recs[j].val = val
			n.tocLen = w.fixedTocLen(n.flags&btnodeLeaf != 0)
			put64(n.raw, 0x10, newXid)
			if err := w.refreshFixedInfo(n, w.omapNodeCount(), 16, 16); err != nil {
				return err
			}
			if _, err := n.rebuild(); err != nil {
				return err
			}
			return w.putNode(n)
		}
		return fmt.Errorf("对象映射里找不到对象 %d 的记录", oid)
	}
	return fmt.Errorf("对象映射树过深")
}

// omapNodeCount 数一下对象映射树里有多少节点（页脚里的 node_count）。
func (w *wEngine) omapNodeCount() uint64 {
	rootP, _, err := w.omapRoot()
	if err != nil {
		return 1
	}
	var count func(p uint64, depth int) uint64
	count = func(p uint64, depth int) uint64 {
		if depth > 12 {
			return 1
		}
		raw, err := w.readBlockStaged(p)
		if err != nil {
			return 1
		}
		n := uint64(1)
		if le16(raw, 0x22) == 0 {
			return n
		}
		valLen := 8
		node, err := parseWNode(p, raw, 16, valLen)
		if err != nil {
			return n
		}
		for _, r := range node.recs {
			if len(r.val) < 8 {
				continue
			}
			n += count(le64(r.val, 0), depth+1)
		}
		return n
	}
	return count(rootP, 0)
}

// omapFixedFits 试算这些固定键值记录能不能放进一个非根叶子。
func (w *wEngine) omapFixedFits(recs []wrec) bool {
	n := &wnode{
		paddr: 0, raw: make([]byte, w.bs), bs: w.bs,
		flags: btnodeLeaf | btnodeFixedKV, recs: recs, tocLen: w.fixedTocLen(true),
	}
	_, err := n.rebuild()
	return err == nil
}

func (w *wEngine) omapSplitRootLeaf(rootP uint64, objRaw []byte, all []wrec, newXid uint64) error {
	i, ok := halfSplit(all, w.omapFixedFits)
	if !ok {
		return fmt.Errorf("对象映射叶子放不下，且没有可行的切点")
	}
	w.adjustVsbBlocks(3)
	pA, err := w.allocBlocks(1)
	if err != nil {
		return fmt.Errorf("对象映射分裂需要新块：%w", err)
	}
	pB, err := w.allocBlocks(1)
	if err != nil {
		return fmt.Errorf("对象映射分裂需要新块：%w", err)
	}
	pR, err := w.allocBlocks(1)
	if err != nil {
		return fmt.Errorf("对象映射分裂需要新块：%w", err)
	}
	tmpl, err := w.readBlockStaged(rootP)
	if err != nil {
		return err
	}
	na, err := w.newTreeNode(pA, pA, 0, btnodeLeaf|btnodeFixedKV, append([]wrec(nil), all[:i]...), tmpl, nil, newXid, objTypeOmap)
	if err != nil {
		return fmt.Errorf("建对象映射左叶子失败：%w", err)
	}
	nb, err := w.newTreeNode(pB, pB, 0, btnodeLeaf|btnodeFixedKV, append([]wrec(nil), all[i:]...), tmpl, nil, newXid, objTypeOmap)
	if err != nil {
		return fmt.Errorf("建对象映射右叶子失败：%w", err)
	}
	rootRecs := []wrec{
		{key: append([]byte(nil), na.recs[0].key...), val: put64b(pA)},
		{key: append([]byte(nil), nb.recs[0].key...), val: put64b(pB)},
	}
	nr, err := w.newTreeNode(pR, pR, 1, btnodeRoot|btnodeFixedKV, rootRecs, tmpl, tmpl[len(tmpl)-btInfoSize:], newXid, objTypeOmap)
	if err != nil {
		return fmt.Errorf("建对象映射新根失败：%w", err)
	}
	for _, n := range []*wnode{na, nb, nr} {
		if err := w.putNode(n); err != nil {
			return err
		}
	}
	put64(objRaw, 0x30, pR)
	apfsSetCksum(objRaw)
	if err := w.d.stage(uint64(w.v.sb.OmapOid), objRaw); err != nil {
		return err
	}
	w.warnings = append(w.warnings, fmt.Sprintf("对象映射根已分裂：新根块 %d", pR))
	return nil
}

// refreshFixedInfo 定长树（对象映射等）的根节点页脚也要跟着记录数走，
// 否则 apfsck 会判定节点「not sane」。
func (w *wEngine) refreshFixedInfo(n *wnode, nodes uint64, keyLen, valLen uint32) error {
	if n.flags&btnodeRoot == 0 {
		return nil
	}
	info := n.raw[len(n.raw)-btInfoSize:]
	put32(info, 16, keyLen)
	put32(info, 20, valLen)
	put64(info, 24, uint64(len(n.recs)))
	put64(info, 32, nodes)
	return nil
}

// readBlockStaged 读块，优先返回本事务里已改过的新内容。
func (w *wEngine) readBlockStaged(paddr uint64) ([]byte, error) {
	if n, ok := w.staged[paddr]; ok {
		return n.rebuild()
	}
	return w.readBlock(paddr)
}

// put64b 把 64 位整数打成 8 字节小端切片（内部节点的子指针）。
func put64b(v uint64) []byte {
	b := make([]byte, 8)
	put64(b, 0, v)
	return b
}

func errDeepSplit(paddr uint64) error {
	return fmt.Errorf("节点剩余空间不足（节点 %d 已满）：这棵树不止一层，暂时只支持对根叶子做分裂", paddr)
}

// ---------------------------------------------------------------- 每次提交的映射刷新

// reRegisterStaged 把本次事务改写过的树节点在对象映射里换一条新记录。
// APFS 要求：块的 o_xid 必须等于当前事务号，对象映射那条记录的键也得是同一个事务号，
// 所以原地改写的节点必须「旧记录标删除 + 新记录登记」，否则 apfsck 会报
// 「transaction id in omap key doesn't match block」或「null transaction id」。
func (w *wEngine) reRegisterStaged(newXid uint64) error {
	type item struct {
		oid   uint64
		paddr uint64
	}
	var items []item
	for paddr, n := range w.staged {
		oid := le64(n.raw, 0x08)
		items = append(items, item{oid: oid, paddr: paddr})
	}
	var recs []omapRec
	for _, it := range items {
		n, ok := w.staged[it.paddr]
		if !ok {
			continue
		}
		put64(n.raw, 0x10, newXid)
		if it.oid == 0 || it.oid < oidMinVirtual {
			continue // 物理对象不进对象映射
		}
		registered := false
		for _, r := range w.omapIdx {
			if r.oid == it.oid && r.xid == newXid && r.paddr == it.paddr {
				registered = true
				break
			}
		}
		if registered {
			continue
		}
		if err := w.omapMarkDeleted(it.oid, newXid); err != nil {
			return err
		}
		recs = append(recs, omapRec{oid: it.oid, xid: newXid, paddr: it.paddr})
	}
	if len(recs) > 0 {
		return w.omapInsertMany(recs, newXid)
	}
	return nil
}
