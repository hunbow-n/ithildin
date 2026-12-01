// Command chatstat inspects an archive: titles matching a query and
// thread rows matching a title substring.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/hunbow-n/ithildin/internal/chats"
)

func main() {
	key, _ := os.ReadFile(os.Args[1] + ".key")
	st, err := chats.Open(os.Args[1], key)
	if err != nil {
		panic(err)
	}
	db := st.DB()
	var n int
	db.QueryRow(`SELECT count(*) FROM titles`).Scan(&n)
	fmt.Println("titles rows:", n)
	rows, err := db.Query(`SELECT id, source, title, messages, subagent FROM threads WHERE title LIKE ?`, "%"+os.Args[2]+"%")
	if err != nil {
		panic(err)
	}
	for rows.Next() {
		var id, msgs, sub int
		var src, t string
		rows.Scan(&id, &src, &t, &msgs, &sub)
		fmt.Println("thread", id, src, t, "msgs", msgs, "sub", sub)
	}
	rows.Close()
	fmt.Println("query terms:", chats.QueryTerms(os.Args[3]))
	rows, err = db.Query(`SELECT rowid FROM titles WHERE titles MATCH ?`, os.Args[4])
	if err != nil {
		fmt.Println("match err:", err)
		return
	}
	for rows.Next() {
		var id int
		rows.Scan(&id)
		fmt.Println("title hit", id)
	}
}

func init() {
	if len(os.Args) > 5 && os.Args[5] == "search" {
		key, _ := os.ReadFile(os.Args[1] + ".key")
		st, _ := chats.Open(os.Args[1], key)
		hits, err := st.Search(context.Background(), chats.Query{Text: os.Args[3], Limit: 5})
		fmt.Println("search err:", err)
		for _, h := range hits {
			fmt.Println(h.Thread.ID, h.Thread.Title, h.Score)
		}
		os.Exit(0)
	}
}
