//go:build windows

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"

	"github.com/blacktop/go-apfs/types"
)

// 原地写回（write-back）：把新内容覆盖到文件「已经占着的那批数据块」上。
//
// 这是 APFS 写入里唯一一个不需要碰元数据树的动作：不改大小、不分配空间、
// 不新建/删除条目、不动 checkpoint，所以没有写事务与校验和的问题。
// 代价是只能把一份文件换成"同尺寸的另一份内容"，不能改大小、不能新增文件。
//
// 之所以把守卫写得这么严，是因为一旦写错位置，坏的是别人照片和文档：
//   - 加密卷：块是密文，写了等于乱码，拒绝；
//   - 快照视图：快照本身是只读历史，拒绝；
//   - 卷上有快照：原地写会改到快照引用的同一批块，拒绝；
//   - 压缩文件（decmpfs）：数据块里不是最终内容，拒绝；
//   - 稀疏文件：空洞没有数据块，逻辑偏移对不上，拒绝；
//   - 硬链接 / 克隆：同一批块被多个文件引用，写了会连带改坏别人，拒绝。
type writePlan struct {
	Path    string
	Size    int64
	Extents []byteExtent
}

// writeBackBlock 用于克隆/硬链接判定：一块数据被更多文件引用，就不能原地写。
type blockUse struct {
	Files int
	Paths []string
}

var errWriteGuard = errors.New("写回被拒绝")

func guardErr(format string, a ...any) error {
	return fmt.Errorf("%w：%s", errWriteGuard, fmt.Sprintf(format, a...))
}

// planWriteBack 检查这个文件能不能安全地原地写回，并给出块布局。
func (v *apfsVolume) planWriteBack(path string, snap uint64) (*writePlan, error) {
	if v.Encrypted {
		return nil, guardErr("这是加密卷（FileVault），数据块是密文，不支持原地写回")
	}
	if snap != 0 {
		return nil, guardErr("快照视图是只读历史，不能写入")
	}
	if snaps, err := v.snapshots(); err == nil && len(snaps) > 0 {
		return nil, guardErr("该卷上有 %d 个快照，原地写会改到快照引用的同一批块；请先在 macOS 上删除快照", len(snaps))
	}
	st, err := v.stat(path, snap)
	if err != nil {
		return nil, err
	}
	switch st.Type {
	case "file":
	case "dir", "link":
		return nil, guardErr("只能写回普通文件，%s 是%s", path, st.Type)
	default:
		return nil, guardErr("只能写回普通文件，%s 的类型未知", path)
	}
	// decmpfs 压缩：数据块里存的是压缩流，写进去不会被解压
	if st.Flag&uint64(types.INODE_HAS_UNCOMPRESSED_SIZE) != 0 || st.RawSize > 0 {
		return nil, guardErr("%s 是压缩文件（decmpfs），数据块内容不是原文，不能原地写回", path)
	}
	if st.Size == 0 {
		return nil, guardErr("%s 是空文件（0 字节），没有可覆盖的数据块", path)
	}
	if st.Nlink > 1 {
		return nil, guardErr("%s 有 %d 个硬链接，写进去会连带改坏其它目录项", path, st.Nlink)
	}

	exts, total, err := v.dataExtents(path, snap)
	if err != nil {
		return nil, err
	}
	if total != int64(st.Size) {
		return nil, guardErr("%s 是稀疏文件或有未映射区间（数据段合计 %d，文件 %d 字节），拒绝写回",
			path, total, st.Size)
	}
	sort.Slice(exts, func(i, j int) bool { return exts[i].Dst < exts[j].Dst })
	var covered int64
	for _, e := range exts {
		if e.Len <= 0 {
			return nil, guardErr("%s 的数据段长度异常（%d）", path, e.Len)
		}
		if e.Off%int64(v.c.bs) != 0 {
			return nil, guardErr("%s 的数据块偏移 %d 不是块大小的整数倍", path, e.Off)
		}
		if e.Dst != covered {
			return nil, guardErr("%s 的数据段在逻辑偏移 %d 处不连续", path, covered)
		}
		covered += e.Len
	}
	if covered != int64(st.Size) {
		return nil, guardErr("%s 的数据段没有完整覆盖文件", path)
	}

	// 克隆/硬链接：同一物理块被多个文件引用时拒绝。APFS 的 clonefile 会让两个
	// 文件共享同一批块，原地写会把另一份也改掉。这里做一次全卷引用扫描，
	// 扫不完（文件太多）就直接拒绝，宁可少写也不误写。
	if err := v.checkBlocksUnshared(exts); err != nil {
		return nil, err
	}
	return &writePlan{Path: path, Size: int64(st.Size), Extents: exts}, nil
}

// checkBlocksUnshared 扫全卷文件的数据段，确认待写块没有被第二个文件引用。
// 超过 walkBudget 个条目就放弃并报错（fail closed）。
func (v *apfsVolume) checkBlocksUnshared(target []byteExtent) error {
	const walkBudget = 500000
	dm := int64(v.c.bs)
	use := make(map[int64]*blockUse, 64)
	need := make(map[int64]bool, 64)
	for _, e := range target {
		// 只记块号，避免块大小不一导致的边界误差
		for off := e.Off; off < e.Off+e.Len; off += dm {
			need[off] = true
		}
	}
	if len(need) == 0 {
		return guardErr("找不到待写入的数据块")
	}
	count, err := v.countBlockUsers(need, use, walkBudget)
	if err != nil {
		return err
	}
	if count > walkBudget {
		return guardErr("卷内条目超过 %d 个，引用扫描没跑完，拒绝写回（请用 macOS 处理）", walkBudget)
	}
	return nil
}

// countBlockUsers 递归遍历卷内所有文件，统计目标块被几个文件用到。
func (v *apfsVolume) countBlockUsers(need map[int64]bool, use map[int64]*blockUse, budget int) (int, error) {
	dm := int64(v.c.bs)
	count := 0
	seen := 0
	var walk func(dir string, depth int) error
	walk = func(dir string, depth int) error {
		if depth > 48 {
			return nil
		}
		ents, err := v.listDirOpt(dir, 0, true)
		if err != nil {
			return nil // 某个目录读不出来不阻断整体扫描，它的文件只是没被计入
		}
		for _, e := range ents {
			seen++
			if seen > budget {
				return errScanBudget
			}
			p := dir + "/" + e.Name
			if dir == "/" {
				p = "/" + e.Name
			}
			switch e.Type {
			case "dir":
				if err := walk(p, depth+1); err != nil {
					return err
				}
			case "file":
				count++
				exts, _, err := v.dataExtents(p, 0)
				if err != nil {
					continue
				}
				for _, ex := range exts {
					for off := ex.Off; off < ex.Off+ex.Len; off += dm {
						if !need[off] {
							continue
						}
						b := use[off]
						if b == nil {
							b = &blockUse{}
							use[off] = b
						}
						if len(b.Paths) == 0 || b.Paths[len(b.Paths)-1] != p {
							b.Files++
							if len(b.Paths) < 8 {
								b.Paths = append(b.Paths, p)
							}
						}
					}
				}
			}
		}
		return nil
	}
	err := walk("/", 0)
	if err == errScanBudget {
		return budget + 1, nil
	}
	for off, b := range use {
		if !need[off] {
			continue
		}
		if b.Files > 1 {
			return 0, guardErr("数据块 %d（偏移块）被 %d 个文件共用（%v），这是 APFS 克隆/硬链接，写进去会改坏另一份", off, b.Files, b.Paths)
		}
	}
	return count, err
}

var errScanBudget = errors.New("scan budget exceeded")

// Overwrite 把 data 逐段写进文件已占用的数据块。
// rw 的坐标原点必须是容器起点（镜像文件要先包一层按分区偏移平移的适配器）。
// 每写完一段立刻读回比对，任何一段不一致就停下并不再继续写。
func (p *writePlan) Overwrite(rw interface {
	io.ReaderAt
	io.WriterAt
}, data []byte) error {
	if int64(len(data)) != p.Size {
		return fmt.Errorf("新内容必须与原文件同尺寸：原文件 %d 字节，给的是 %d 字节", p.Size, len(data))
	}
	const chunk = 1 << 20
	var done int64
	for _, e := range p.Extents {
		part := data[e.Dst : e.Dst+e.Len]
		for off := int64(0); off < e.Len; off += chunk {
			n := e.Len - off
			if n > chunk {
				n = chunk
			}
			seg := part[off : off+n]
			if _, err := rw.WriteAt(seg, e.Off+off); err != nil {
				return fmt.Errorf("写入第 %d 段（设备偏移 %d）失败：%w", done, e.Off+off, err)
			}
			done++
		}
	}
	// 先落盘再回读：写完立刻读同一个句柄，读到的是页缓存，不是介质。
	// 真出错（坏块、静默损坏）只有 Sync 之后的重读才看得见。
	if s, ok := rw.(interface{ Sync() error }); ok {
		if err := s.Sync(); err != nil {
			return fmt.Errorf("落盘失败：%w", err)
		}
	}
	done = 0
	for _, e := range p.Extents {
		part := data[e.Dst : e.Dst+e.Len]
		for off := int64(0); off < e.Len; off += chunk {
			n := e.Len - off
			if n > chunk {
				n = chunk
			}
			seg := part[off : off+n]
			got := make([]byte, n)
			if _, err := io.ReadFull(io.NewSectionReader(rw, e.Off+off, n), got); err != nil {
				return fmt.Errorf("写完回读失败：%w", err)
			}
			if !bytes.Equal(got, seg) {
				return fmt.Errorf("写完回读不一致（设备偏移 %d，%d 字节），已停止写入", e.Off+off, n)
			}
			done++
		}
	}
	return nil
}

// Original 读回当前内容，用于写前备份（调用方负责落盘）。
func (p *writePlan) Original(r io.ReaderAt) ([]byte, error) {
	// 必须按数据段读：文件的物理块从 e.Off 开始，不是容器偏移 0。
	// 以前先试 ReadAt(buf, 0) —— 容器头恰好也是"文件大小"那么多字节、
	// 且不报错，备份文件里存的其实是超级块，回滚时会把盘写坏。
	buf := make([]byte, p.Size)
	for _, e := range p.Extents {
		seg := buf[e.Dst : e.Dst+e.Len]
		if _, err := io.ReadFull(io.NewSectionReader(r, e.Off, e.Len), seg); err != nil {
			return nil, fmt.Errorf("备份读第 %d 字节处失败：%w", e.Dst, err)
		}
	}
	if int64(len(buf)) != p.Size {
		return nil, fmt.Errorf("读回长度 %d 与文件大小 %d 不符", len(buf), p.Size)
	}
	return buf, nil
}

// offsetWriter 给以容器为原点的写入加一个固定偏移（分区起点）。
type offsetWriter struct {
	f interface {
		io.ReaderAt
		io.WriterAt
	}
	base int64
	mu   sync.Mutex
}

func (o *offsetWriter) ReadAt(p []byte, off int64) (int, error) {
	return o.f.ReadAt(p, o.base+off)
}

func (o *offsetWriter) WriteAt(p []byte, off int64) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.f.WriteAt(p, o.base+off)
}

// Sync 让 Overwrite 能在回读前真正落盘（*os.File 有，包一层也要转出去）。
func (o *offsetWriter) Sync() error {
	if s, ok := o.f.(interface{ Sync() error }); ok {
		return s.Sync()
	}
	return nil
}
