package main

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/blacktop/go-apfs/types"
)

// countingReaderAt 记录「谁在被读、从哪读、读了多少」：
// 按范围读的核心承诺是「起点之前的数据一个字节都不碰」，只能靠这个证。
type countingReaderAt struct {
	r       io.ReaderAt
	reads   int
	bytes   int64
	minOff  int64
	maxEnd  int64
	untouch bool
	size    int64
}

func newCounting(r io.ReaderAt, size int64) *countingReaderAt {
	return &countingReaderAt{r: r, size: size, minOff: -1}
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.reads++
	c.bytes += int64(n)
	if c.minOff < 0 || off < c.minOff {
		c.minOff = off
	}
	if off+int64(n) > c.maxEnd {
		c.maxEnd = off + int64(n)
	}
	return n, err
}

// fakeImage 是一块可寻址的假盘：每个物理块写入自己的块号，
// 读错位置会立刻在内容上暴露出来。
func fakeImage(blocks int, bs int64) []byte {
	buf := make([]byte, int64(blocks)*bs)
	for i := 0; i < blocks; i++ {
		for j := int64(0); j < bs; j++ {
			buf[int64(i)*bs+j] = byte(i % 251)
		}
	}
	return buf
}

// 文件布局：逻辑 0..4096 在物理块 2；4096..8192 是空洞；8192..12288 在物理块 5；之后是尾部空洞。
func testLayout(bs int64) ([]types.FileExtent, int64) {
	fexts := []types.FileExtent{
		{Address: 0, Block: 2, Length: uint64(bs)},
		{Address: uint64(2 * bs), Block: 5, Length: uint64(bs)},
	}
	return fexts, 4 * bs
}

func expectedSlice(fexts []types.FileExtent, bs, size int64, img []byte) []byte {
	out := make([]byte, size)
	for _, f := range fexts {
		copy(out[int64(f.Address):int64(f.Address)+int64(f.Length)],
			img[int64(f.Block)*bs:int64(f.Block)*bs+int64(f.Length)])
	}
	return out
}

func TestCopyExtentsRangeMatchesFullRead(t *testing.T) {
	const bs = 4096
	fexts, size := testLayout(bs)
	img := fakeImage(16, bs)
	want := expectedSlice(fexts, bs, size, img)

	cases := []struct{ off, n int64 }{
		{0, size}, {0, 100}, {100, 1000}, {bs - 10, 20}, {bs, 1}, // 空洞第一个字节
		{2 * bs, 50}, {2*bs + 100, 500}, {size - 1, 1}, {size - 10, 100}, // 越界会被夹到文件尾
		{size, 50}, {0, 0},
	}
	for _, c := range cases {
		var buf bytes.Buffer
		n, err := copyExtentsRange(&buf, bytes.NewReader(img), bs, size, fexts, c.off, c.n)
		gotB := buf.Bytes()
		if err != nil {
			t.Fatalf("off=%d n=%d: %v", c.off, c.n, err)
		}
		// 期望区间：夹到 [0,size) 内
		start := c.off
		if start > size {
			start = size
		}
		end := start + c.n
		if end > size {
			end = size
		}
		wantSlice := want[start:end]
		if !bytes.Equal(gotB, wantSlice) {
			t.Fatalf("off=%d n=%d 内容不符：got %d 字节 want %d 字节", c.off, c.n, len(gotB), len(wantSlice))
		}
		if n != int64(len(wantSlice)) {
			t.Fatalf("off=%d n=%d 返回字节数 %d，应为 %d", c.off, c.n, n, len(wantSlice))
		}
	}
}

func TestCopyExtentsRangeDoesNotReadBeforeOffset(t *testing.T) {
	const bs = 4096
	fexts, size := testLayout(bs)
	img := fakeImage(16, bs)

	// 1) 整段落在空洞里：一个字节都不该从设备读
	cr := newCounting(bytes.NewReader(img), int64(len(img)))
	_, err := copyExtentsRange(io.Discard, cr, bs, size, fexts, bs+100, 500)
	if err != nil {
		t.Fatal(err)
	}
	if cr.reads != 0 {
		t.Fatalf("读空洞不该碰设备，实际读了 %d 次、%d 字节", cr.reads, cr.bytes)
	}

	// 2) 落在第二段中间：只读这一段里被请求的那几个字节
	cr = newCounting(bytes.NewReader(img), int64(len(img)))
	_, err = copyExtentsRange(io.Discard, cr, bs, size, fexts, 2*bs+100, 300)
	if err != nil {
		t.Fatal(err)
	}
	if cr.bytes != 300 {
		t.Fatalf("只该读 300 字节，实际 %d", cr.bytes)
	}
	if want := int64(5*bs + 100); cr.minOff != want {
		t.Fatalf("起始物理偏移应为 %d，实际 %d（说明又从头读了）", want, cr.minOff)
	}
	if want := int64(5*bs + 400); cr.maxEnd != want {
		t.Fatalf("结束位置应为 %d，实际 %d", want, cr.maxEnd)
	}
}

func TestCopyExtentsHandlesOverlapAndTailHole(t *testing.T) {
	const bs = 4096
	// 第二段和第一段重叠 2048 字节；文件尾 4096 字节没有任何数据段
	fexts := []types.FileExtent{
		{Address: 0, Block: 3, Length: 2 * bs},
		{Address: bs, Block: 7, Length: 2 * bs}, // Address 4096..12288
	}
	size := int64(4 * bs)
	img := fakeImage(16, bs)
	var buf2 bytes.Buffer
	if _, err := copyExtents(&buf2, bytes.NewReader(img), bs, size, fexts); err != nil {
		t.Fatal(err)
	}
	gotB := buf2.Bytes()
	if int64(len(gotB)) != size {
		t.Fatalf("输出长度 %d，应为 %d", len(gotB), size)
	}

	// 重叠区按「先到先得」：4096..6144 仍来自第一段
	if !bytes.Equal(gotB[bs:bs+2048], img[3*bs+bs:3*bs+bs+2048]) {
		t.Fatal("重叠区应保留第一段内容")
	}
	// 尾部空洞全是零
	tail := gotB[int64(bs)*3 : size]
	for _, b := range tail {
		if b != 0 {
			t.Fatal("尾部空洞应补零")
		}
	}
}

// 真镜像上核对：readFileRange 取出的每一段都必须与全量读的对应切片逐字节一致。
func TestReadFileRangeOnRealImage(t *testing.T) {
	imgPath := os.Getenv("APFS_IMG")
	if imgPath == "" {
		t.Skip("设置 APFS_IMG 指向 APFS 镜像后运行")
	}
	f, c := openImg(t, imgPath)
	defer f.Close()
	vol := c.volumes[0]
	path := firstFile(t, vol)

	var full bytes.Buffer
	size, err := vol.readFile(path, 0, &full)
	if err != nil {
		t.Fatal(err)
	}
	fullB := full.Bytes()

	offs := []int64{0, 100, int64(len(fullB)) / 2, int64(len(fullB)) - 50, int64(len(fullB)), int64(len(fullB)) + 100}
	for _, off := range offs {
		var part bytes.Buffer
		n, err := vol.readFileRange(path, 0, off, 200, &part)
		if err != nil {
			t.Fatalf("off=%d: %v", off, err)
		}
		start := off
		if start > int64(len(fullB)) {
			start = int64(len(fullB))
		}
		end := start + 200
		if end > int64(len(fullB)) {
			end = int64(len(fullB))
		}
		if !bytes.Equal(part.Bytes(), fullB[start:end]) {
			t.Fatalf("off=%d 内容与全量读不一致", off)
		}
		if n != end-start {
			t.Fatalf("off=%d 返回 %d 字节，应为 %d", off, n, end-start)
		}
	}
	if size != int64(len(fullB)) {
		t.Fatalf("readFile 返回 %d，实际 %d", size, len(fullB))
	}
}
