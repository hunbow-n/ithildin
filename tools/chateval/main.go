// Command chateval measures known-item search quality on a real archive:
// for random threads it builds a query from distinctive words of one of
// your own messages (or its title) and records the rank of that thread.
package main

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hunbow-n/ithildin/internal/chats"
)

func main() {
	key, _ := os.ReadFile(os.Args[1] + ".key")
	st, err := chats.Open(os.Args[1], key)
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	ths, _ := st.Threads(ctx, 0, "", 10000)
	r := rand.New(rand.NewSource(42))
	// Document frequency of words, to pick distinctive ones.
	df := map[string]int{}
	userMsgs := map[int64][]string{}
	for _, t := range ths {
		msgs, _ := st.Messages(ctx, t.ID, chats.MessagesOpts{MaxBytes: 4000})
		seen := map[string]bool{}
		for _, m := range msgs {
			if m.Role == "user" && m.Kind == chats.KindText && utf8.RuneCountInString(m.Text) > 40 && !strings.Contains(m.Text, "<pasted_content") {
				userMsgs[t.ID] = append(userMsgs[t.ID], m.Text)
			}
			chats.Words(m.Text, func(w string, _, _ int) bool {
				s := chats.Stem(w)
				if !seen[s] {
					seen[s] = true
					df[s]++
				}
				return true
			})
		}
	}
	type res struct{ rank int }
	var ranks []int
	var lat []time.Duration
	kinds := map[string][2]int{}
	for _, mode := range []string{"message", "title", "noisy"} {
		n := 0
		for _, i := range r.Perm(len(ths)) {
			t := ths[i]
			var q string
			switch mode {
			case "message":
				ms := userMsgs[t.ID]
				if len(ms) == 0 {
					continue
				}
				q = pick(ms[r.Intn(len(ms))], df, r, 3)
			case "noisy":
				ms := userMsgs[t.ID]
				if len(ms) == 0 {
					continue
				}
				q = pick(ms[r.Intn(len(ms))], df, r, 3)
				if q == "" {
					continue
				}
				// One word misremembered.
				ws := strings.Fields(q)
				ws[r.Intn(len(ws))] = []string{"бегемот", "радуга", "кофейник", "паровоз", "фонарик"}[r.Intn(5)]
				q = strings.Join(ws, " ")
			case "title":
				if utf8.RuneCountInString(t.Title) < 12 || strings.HasPrefix(t.Title, "(") {
					continue
				}
				q = pick(t.Title, df, r, 2)
			}
			if q == "" {
				continue
			}
			t0 := time.Now()
			hits, err := st.Search(ctx, chats.Query{Text: q, Limit: 10})
			lat = append(lat, time.Since(t0))
			if err != nil {
				continue
			}
			rank := 0
			for j, h := range hits {
				if h.Thread.ID == t.ID {
					rank = j + 1
					break
				}
			}
			ranks = append(ranks, rank)
			k := kinds[mode]
			if rank == 1 {
				k[0]++
			}
			if rank >= 1 && rank <= 5 {
				k[1]++
			}
			kinds[mode] = k
			if rank == 0 && n < 3 {
				fmt.Printf("  miss (%s): %q -> %q\n", mode, q, t.Title)
			}
			n++
			if n >= 100 {
				break
			}
		}
		k := kinds[mode]
		fmt.Printf("%s queries: %d, top-1 %.0f%%, top-5 %.0f%%\n", mode, n, 100*float64(k[0])/float64(n), 100*float64(k[1])/float64(n))
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	fmt.Printf("latency p50 %v, p95 %v, max %v over %d queries\n", lat[len(lat)/2].Round(time.Microsecond), lat[len(lat)*95/100].Round(time.Microsecond), lat[len(lat)-1].Round(time.Microsecond), len(lat))
	_ = ranks
}

// pick chooses n distinctive words (rare across threads, not too rare).
func pick(text string, df map[string]int, r *rand.Rand, n int) string {
	type cand struct {
		w  string
		df int
	}
	var cs []cand
	seen := map[string]bool{}
	chats.Words(text, func(w string, _, _ int) bool {
		s := chats.Stem(w)
		if utf8.RuneCountInString(w) < 4 || seen[s] || df[s] < 2 {
			return true
		}
		seen[s] = true
		cs = append(cs, cand{w, df[s]})
		return true
	})
	if len(cs) < n {
		return ""
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].df < cs[j].df })
	cs = cs[:min(len(cs), n+2)]
	r.Shuffle(len(cs), func(i, j int) { cs[i], cs[j] = cs[j], cs[i] })
	var ws []string
	for _, c := range cs[:n] {
		ws = append(ws, c.w)
	}
	return strings.Join(ws, " ")
}
