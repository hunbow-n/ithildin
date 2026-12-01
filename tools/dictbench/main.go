package main

import (
	"fmt"
	"os"
	"time"

	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/klauspost/compress/zstd"
)

func main() {
	key, _ := os.ReadFile(os.Args[1] + ".key")
	st, err := chats.Open(os.Args[1], key)
	if err != nil {
		panic(err)
	}
	dec, _ := zstd.NewReader(nil)
	rows, _ := st.DB().Query(`SELECT m.thread_id, m.kind, b.z FROM messages m JOIN blobs b ON b.hash=m.hash ORDER BY m.thread_id, m.seq`)
	threads := map[int64][]byte{}
	var images, raw int
	for rows.Next() {
		var tid int64
		var k string
		var z []byte
		rows.Scan(&tid, &k, &z)
		b, _ := dec.DecodeAll(z, nil)
		if k == "image" {
			images += len(b)
			continue
		}
		raw += len(b)
		threads[tid] = append(append(threads[tid], b...), 0)
	}
	rows.Close()
	for _, lvl := range []zstd.EncoderLevel{zstd.SpeedDefault, zstd.SpeedBetterCompression, zstd.SpeedBestCompression} {
		enc, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(lvl), zstd.WithWindowSize(8<<20), zstd.WithEncoderConcurrency(1))
		t0 := time.Now()
		var z int
		var biggest []byte
		for _, b := range threads {
			zb := enc.EncodeAll(b, nil)
			z += len(zb)
			if len(zb) > len(biggest) {
				biggest = zb
			}
		}
		ct := time.Since(t0)
		t1 := time.Now()
		out, _ := dec.DecodeAll(biggest, nil)
		fmt.Printf("per-thread %v: %.1f MB (no images, %d threads) -> %.1f MB (%.1fx), compress %v; biggest thread %.1f MB -> unpack %v\n",
			lvl, float64(raw)/1e6, len(threads), float64(z)/1e6, float64(raw)/float64(z), ct.Round(time.Millisecond), float64(len(out))/1e6, time.Since(t1).Round(time.Microsecond))
	}
	fmt.Printf("images: %.1f MB\n", float64(images)/1e6)
}
