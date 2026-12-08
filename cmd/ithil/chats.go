package main

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

func cmdChats(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: ithil chats search QUERY | sync | status | projects | show ID")
	}
	c := mustClient()
	switch args[0] {
	case "search":
		if len(args) < 2 {
			return errors.New("usage: ithil chats search QUERY")
		}
		var r struct {
			Hits []struct {
				Thread struct {
					ID      int64  `json:"id"`
					Source  string `json:"source"`
					Title   string `json:"title"`
					Project string `json:"project"`
				} `json:"thread"`
				Seq     int    `json:"seq"`
				Time    int64  `json:"ts_ms"`
				Snippet string `json:"snippet"`
				Partial bool   `json:"partial"`
			} `json:"hits"`
			Ms float64 `json:"ms"`
		}
		if err := c.do("GET", "/api/chats/search?limit=10&q="+url.QueryEscape(strings.Join(args[1:], " ")), nil, &r); err != nil {
			return err
		}
		for _, h := range r.Hits {
			p := ""
			if h.Partial {
				p = "  (partial)"
			}
			fmt.Printf("#%d  %s · %s · %s · %s%s\n    %s\n\n", h.Thread.ID, h.Thread.Source, h.Thread.Project, h.Thread.Title,
				time.UnixMilli(h.Time).Format("2006-01-02"), p, h.Snippet)
		}
		fmt.Printf("%d results in %.1f ms. Read one: ithil chats show ID\n", len(r.Hits), r.Ms)
		return nil
	case "show":
		if len(args) != 2 {
			return errors.New("usage: ithil chats show ID")
		}
		var r struct {
			Thread struct {
				Title, Source, Project, Cwd string
			} `json:"thread"`
			Resume   string `json:"resume"`
			Messages []struct {
				Seq  int    `json:"seq"`
				Role string `json:"role"`
				Text string `json:"text"`
			} `json:"messages"`
		}
		if err := c.do("GET", "/api/chats/threads/"+url.PathEscape(args[1]), nil, &r); err != nil {
			return err
		}
		fmt.Printf("# %s (%s, %s)\n\n", r.Thread.Title, r.Thread.Source, r.Thread.Project)
		for _, m := range r.Messages {
			t := m.Text
			if len(t) > 1500 {
				t = t[:1500] + "…"
			}
			fmt.Printf("[%d] %s: %s\n\n", m.Seq, m.Role, t)
		}
		if r.Resume != "" {
			fmt.Println("Continue: " + r.Resume)
		}
		return nil
	case "sync":
		var r map[string]any
		if err := c.do("POST", "/api/chats/sync", nil, &r); err != nil {
			return err
		}
		fmt.Printf("scanned %v, imported %v, unchanged %v, %v ms\n", r["scanned"], r["imported"], r["unchanged"], r["ms"])
		if e, ok := r["errors"].([]any); ok && len(e) > 0 {
			fmt.Println("errors:", e)
		}
		return nil
	case "status":
		var r map[string]any
		if err := c.do("GET", "/api/chats/status", nil, &r); err != nil {
			return err
		}
		fmt.Printf("threads %v, projects %v, by agent %v, stored %.1f MB\n", r["threads"], r["projects"], r["by_source"], toF(r["stored_bytes"])/1e6)
		return nil
	case "projects":
		var ps []struct {
			ID      int64  `json:"id"`
			Name    string `json:"name"`
			Threads int    `json:"threads"`
		}
		if err := c.do("GET", "/api/chats/projects", nil, &ps); err != nil {
			return err
		}
		for _, p := range ps {
			fmt.Printf("%4d  %-36s %d threads\n", p.ID, p.Name, p.Threads)
		}
		return nil
	}
	return fmt.Errorf("unknown chats command %q", args[0])
}

func toF(v any) float64 {
	f, _ := v.(float64)
	return f
}
