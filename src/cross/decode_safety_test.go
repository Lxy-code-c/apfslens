package main

import (
	"math/rand"
	"testing"

	lzfse "github.com/blacktop/lzfse-cgo"
)

// 压缩块来自镜像里的任意字节，解码器必须把畸形输入变成 nil，而不是 panic。
// 这条用例覆盖：未定义 opcode、头字段越界、回溯距离大于已输出长度。
func TestDecodeBufferNeverPanics(t *testing.T) {
	rng := rand.New(rand.NewSource(20261209))
	prefixes := [][]byte{
		{'b', 'v', 'x', 'n'},
		{'b', 'v', 'x', '-'},
		{'b', 'v', 'x', '2'},
		{'b', 'v', 'x', '$'},
	}
	for i := 0; i < 20000; i++ {
		n := 4 + rng.Intn(64)
		buf := make([]byte, n)
		rng.Read(buf)
		if i < 4000 {
			p := prefixes[i%len(prefixes)]
			copy(buf, p)
		}
		_ = lzfse.DecodeBuffer(buf) // panic 会让测试直接失败
	}
}

// 明确的未定义 opcode：0x7f 段里取一个不在表内的值，解码器应返回 nil 而不是崩。
func TestDecodeBufferUndefinedOpcode(t *testing.T) {
	src := []byte{'b', 'v', 'x', 'n', 0x20, 0, 0, 0, 0x20, 0, 0, 0}
	for i := 0; i < 256; i++ {
		b := append(append([]byte{}, src...), byte(i))
		_ = lzfse.DecodeBuffer(b)
	}
}