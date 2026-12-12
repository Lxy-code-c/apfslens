package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	fde "github.com/go-fde/apfs"
	"github.com/blacktop/go-apfs/types"
)

// FileVault 解锁：纯 Go，三个平台同一套代码。
//
// 布局事实：真实 FileVault 容器里，块 0 的 NXSB 与 checkpoint 描述区是明文，
// 卷元数据块是密文。所以先把「块 0 明文 + 其余解密」拼起来试，不行再试
// 全解密直读，最后试「块 0 + checkpoint 描述区明文」。这条顺序在 Windows 版
// 已经跑过一次，这里是同一套逻辑的平台无关版本。

// errReadOnly 是写操作的统一拒绝：解锁只读盘不该往回写。
var errReadOnly = errors.New("只读模式，禁止写入")

// roDevice 让 *os.File 满足 go-fde 的 blockRW（ReadAt/WriteAt/Close），
// 但写永远失败——即使密码算错也不会改到盘上。
type roDevice struct{ f *os.File }

func (r roDevice) ReadAt(p []byte, off int64) (int, error)  { return r.f.ReadAt(p, off) }
func (r roDevice) WriteAt(p []byte, off int64) (int, error) { return 0, errReadOnly }
func (r roDevice) Close() error                             { return nil }

// spliceBlock 是判定「明文/密文」的分块粒度。APFS 超级块里写的是 4K~64K，
// 但明文区永远按 4K 对齐（块 0 与描述区都满足），用 4K 切就够了。
const spliceBlock = 4096

type splicedReader struct {
	pb          []byte // 复用的整块缓冲（单 goroutine 顺序读，不需要池）
	raw         io.ReaderAt
	dec         *fde.Device
	plainBlocks int64 // 头部保持明文的块数（通常是 1：块 0 的 NXSB）
	plainFrom   int64 // 额外的明文区起点（块号），0 表示没有
	plainCount  int64 // 额外明文区的块数
}

func (s *splicedReader) buf() []byte {
	if len(s.pb) != spliceBlock {
		s.pb = make([]byte, spliceBlock)
	}
	return s.pb
}

func (s *splicedReader) ReadAt(p []byte, off int64) (int, error) {
	total := 0
	for total < len(p) {
		cur := off + int64(total)
		blk := cur / spliceBlock
		inBlk := cur % spliceBlock
		need := int64(len(p) - total)
		want := spliceBlock - inBlk
		if need < want {
			want = need
		}
		blkStart := blk * spliceBlock

		// 选源：头部明文区与额外明文区读原盘，其余走解密层
		var dec *fde.Device
		if !(blk < s.plainBlocks || (s.plainCount > 0 && blk >= s.plainFrom && blk < s.plainFrom+s.plainCount)) {
			dec = s.dec
		}

		// 解密层只接受扇区对齐的整块读（XTS 是逐 512B 扇区做的，
		// 读 8 字节会报 "length is not a multiple of sector size"），
		// 所以一律「先整块读进 buf，再切出需要的那一段」。跨块时块尾的
		// 1 个字节也走这条路，否则会退化成 1 字节读而失败。
		buf := s.buf()
		n, err := readSome(dec, s.raw, buf, blkStart)
		if n < int(inBlk)+int(want) {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return total, err
		}
		copy(p[total:total+int(want)], buf[inBlk:inBlk+want])
		total += int(want)
	}
	return total, nil
}

// readSome 尝试读一块，返回读到的字节数（文件尾部可能不足一块）。
func readSome(dec *fde.Device, raw io.ReaderAt, dst []byte, off int64) (int, error) {
	if dec != nil {
		n, err := dec.ReadAt(dst, off)
		if n > 0 {
			return n, nil
		}
		return n, err
	}
	n, err := raw.ReadAt(dst, off)
	if n > 0 {
		return n, nil
	}
	return n, err
}

// unlockContainer 用 FileVault 密码解密容器，返回可解析的 ReaderAt。
func unlockContainer(f *os.File, size int64, pass string) (*apfsContainer, error) {
	dec, err := fde.OpenFrom(roDevice{f: f}, []byte(pass))
	if err != nil {
		return nil, fmt.Errorf("密码不正确或容器没有可用的 FileVault 密钥：%v", err)
	}
	// 1) 块 0 明文 + 其余解密（最常见）
	if c, err := openAPFSContainer(&splicedReader{raw: f, dec: dec, plainBlocks: 1}, size); err == nil {
		return c, nil
	}
	// 2) 全解密直读
	c2err := error(nil)
	if c, err := openAPFSContainer(dec, size); err == nil {
		return c, nil
	} else {
		c2err = err
	}
	// 3) 块 0 + checkpoint 描述区明文：描述区位置从 NXSB 的 XpDescBase/Count 取
	if base, cnt, ok := nxDescRange(f); ok && cnt > 0 && cnt < 64 {
		sp := &splicedReader{raw: f, dec: dec, plainBlocks: 1, plainFrom: int64(base), plainCount: int64(cnt)}
		if c, err := openAPFSContainer(sp, size); err == nil {
			return c, nil
		}
	}
	return nil, fmt.Errorf("密码正确但容器结构解析失败：%v", c2err)
}

// nxDescRange 从块 0 的 NXSB（明文）里取 checkpoint 描述区的位置。
// 解密层读块 0 会得到乱码（块 0 本来就是明文），必须直接读原盘。
func nxDescRange(f *os.File) (uint64, uint32, bool) {
	buf := make([]byte, 4096)
	if _, err := f.ReadAt(buf, 0); err != nil {
		return 0, 0, false
	}
	var nx types.NxSuperblock
	if err := binary.Read(bytes.NewReader(buf), binary.LittleEndian, &nx); err != nil {
		return 0, 0, false
	}
	if nx.Magic.String() != types.NX_MAGIC {
		return 0, 0, false
	}
	// 最高位是「临时」标志，取真实块数时清掉
	return nx.XpDescBase, nx.XpDescBlocks &^ (1 << 31), true
}
