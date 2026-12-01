// Command chatbench imports the local agent history into a throwaway
// archive and measures size, import time and search latency.
//
//	go run ./tools/chatbench -db /tmp/x.db "заклепки сапоги" "kill switch"
package main

import (
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/mask"
)

func main() {
	dbPath := flag.String("db", "", "archive path")
	flag.Parse()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	if b, err := os.ReadFile(*dbPath + ".key"); err == nil {
		key = b
	} else {
		_ = os.WriteFile(*dbPath+".key", key, 0o600)
	}
	st, err := chats.Open(*dbPath, key)
	if err != nil {
		panic(err)
	}
	defer st.Close()
	secrets := mask.New(mask.NewTable(), mask.Options{Types: map[mask.Type]bool{mask.Secret: true}})
	home, _ := os.UserHomeDir()
	sy := &chats.Syncer{Store: st, Home: home, Redact: func(s string) string { out, _ := secrets.Mask(s); return out }}
	for i := 0; i < 2; i++ {
		t0 := time.Now()
		r := sy.Run(context.Background())
		fmt.Printf("sync #%d: %v scanned=%v imported=%v unchanged=%d merged=%d errors=%d\n", i+1, time.Since(t0).Round(time.Millisecond), r.Scanned, r.Imported, r.Skipped, r.Merged, len(r.Errors))
		for _, e := range r.Errors[:min(5, len(r.Errors))] {
			fmt.Println("  err:", e)
		}
	}
	s, _ := st.Stats()
	fi, _ := os.Stat(*dbPath)
	wal, _ := os.Stat(*dbPath + "-wal")
	var walSize int64
	if wal != nil {
		walSize = wal.Size()
	}
	fmt.Printf("archive: %d projects, %d threads %v, %d messages (%d indexed), %d blobs; text %.1f MB -> stored %.1f MB; file %.1f MB (+wal %.1f MB)\n",
		s.Projects, s.Threads, s.BySource, s.Messages, s.Indexed, s.Blobs, float64(s.RawBytes)/1e6, float64(s.ZBytes)/1e6, float64(fi.Size())/1e6, float64(walSize)/1e6)
	for _, q := range flag.Args() {
		var hits []chats.Hit
		t0 := time.Now()
		const n = 20
		for i := 0; i < n; i++ {
			hits, err = st.Search(context.Background(), chats.Query{Text: q, Limit: 5})
		}
		fmt.Printf("\nsearch %q: %v avg, %d hits, err=%v\n", q, (time.Since(t0) / n).Round(time.Microsecond), len(hits), err)
		for _, h := range hits {
			fmt.Printf("  [%s] %s / %s (%s) score %.1f x%d\n     %s\n", h.Thread.Source, h.Thread.Project, h.Thread.Title,
				time.UnixMilli(h.Time).Format("2006-01-02"), h.Score, h.Matches, strings.TrimSpace(h.Snippet[:min(len(h.Snippet), 260)]))
		}
	}
}
