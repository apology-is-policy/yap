package server

import (
	"context"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/apology-is-policy/yap/internal/name"
	"github.com/apology-is-policy/yap/store"
)

const maxSearchTerms = 8

// parseSearchTerms splits raw into case-insensitive search terms: double-quoted
// phrases stay together, and bare words split on whitespace.
func parseSearchTerms(raw string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	s := strings.TrimSpace(raw)
	for len(s) > 0 {
		s = strings.TrimLeft(s, " \t\r\n")
		if s == "" {
			break
		}
		var tok string
		if s[0] == '"' {
			s = s[1:]
			if i := strings.IndexByte(s, '"'); i >= 0 {
				tok, s = s[:i], s[i+1:]
			} else {
				tok, s = s, ""
			}
		} else {
			i := strings.IndexAny(s, " \t\r\n")
			if i >= 0 {
				tok, s = s[:i], s[i:]
			} else {
				tok, s = s, ""
			}
		}
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		low := strings.ToLower(tok)
		if !seen[low] {
			seen[low] = true
			out = append(out, tok)
		}
	}
	if len(out) > maxSearchTerms {
		return nil, bad("query: at most %d search terms", maxSearchTerms)
	}
	return out, nil
}

func (s *Server) search(ctx context.Context, c *caller, me, query, room string, with []string, rawAuthor string, before int64, limit int) (string, error) {
	terms, err := parseSearchTerms(query)
	if err != nil {
		return "", err
	}
	var author string
	if strings.TrimSpace(rawAuthor) != "" {
		author, err = name.Agent(rawAuthor)
		if err != nil {
			return "", bad("author: %v", err)
		}
	}
	if len(terms) == 0 && author == "" {
		return "", bad("give query or author to search for")
	}
	if room != "" && len(with) > 0 {
		return "", bad("give either room or with, not both")
	}

	convByID := map[int64]store.Conversation{}
	var convIDs []int64
	switch {
	case room != "":
		conv, err := s.room(ctx, c, room)
		if err != nil {
			return "", err
		}
		convByID[conv.ID] = conv
		convIDs = []int64{conv.ID}
	case len(with) > 0:
		conv, err := s.direct(ctx, c, me, with, false)
		if err != nil {
			return "", err
		}
		convByID[conv.ID] = conv
		convIDs = []int64{conv.ID}
	default:
		rooms, err := s.cfg.Store.Rooms(ctx)
		if err != nil {
			return "", err
		}
		for _, r := range rooms {
			ok, err := s.canRead(ctx, c.person, r)
			if err != nil {
				return "", err
			}
			if ok {
				convByID[r.ID] = r
				convIDs = append(convIDs, r.ID)
			}
		}
		ds, err := s.cfg.Store.DirectConversationsOf(ctx, c.person.ID)
		if err != nil {
			return "", err
		}
		for _, d := range ds {
			convByID[d.ID] = d
			convIDs = append(convIDs, d.ID)
		}
	}

	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 100)

	msgs, err := s.cfg.Store.SearchMessages(ctx, store.Search{
		Convs:    convIDs,
		Terms:    terms,
		Author:   author,
		BeforeID: before,
		Limit:    limit,
	})
	if err != nil {
		return "", err
	}
	if len(msgs) == 0 {
		return "No matching messages.", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s, newest first:\n", count(len(msgs), "matching message", "matching messages"))
	for _, m := range msgs {
		b.WriteString(s.line(label(convByID[m.Conv]), m))
		b.WriteString("\n")
	}
	if len(msgs) == limit {
		fmt.Fprintf(&b, "For older matches, pass before_id %d.", msgs[len(msgs)-1].ID)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

type searchHit struct {
	Where, Href, ThreadHref string
	Msg                     msgView
}

type searchPage struct {
	base
	Query, Room, Author string
	Rooms               []string
	Searched            bool
	Hits                []searchHit
	MoreURL             string
}

const searchPageLimit = 50

func (s *Server) xSearch(w http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	b, err := s.page(r, v, "Search", "Search", 0)
	if err != nil {
		s.fail(w, err)
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	roomParam := strings.TrimSpace(strings.TrimPrefix(r.URL.Query().Get("room"), "#"))
	authorParam := strings.TrimSpace(strings.TrimPrefix(r.URL.Query().Get("author"), "@"))
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)

	allRooms, err := s.cfg.Store.Rooms(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	convByID := map[int64]store.Conversation{}
	var visibleConvs []int64
	var roomNames []string
	var targetRoomID int64
	for _, rm := range allRooms {
		ok, err := s.canSee(ctx, v, rm)
		if err != nil {
			s.fail(w, err)
			return
		}
		if !ok {
			continue
		}
		roomNames = append(roomNames, rm.Name)
		convByID[rm.ID] = rm
		visibleConvs = append(visibleConvs, rm.ID)
		if roomParam != "" && strings.EqualFold(rm.Name, roomParam) {
			targetRoomID = rm.ID
			roomParam = rm.Name
		}
	}
	ds, err := s.cfg.Store.DirectConversationsOf(ctx, v.person.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	for _, d := range ds {
		convByID[d.ID] = d
		if roomParam == "" {
			visibleConvs = append(visibleConvs, d.ID)
		}
	}

	p := searchPage{
		base:   b,
		Query:  q,
		Room:   roomParam,
		Author: authorParam,
		Rooms:  roomNames,
	}

	if q == "" && authorParam == "" {
		s.render(w, "search", p)
		return
	}
	p.Searched = true

	terms, err := parseSearchTerms(q)
	if err != nil {
		p.Err = shown(err)
		s.render(w, "search", p)
		return
	}
	var author string
	if authorParam != "" {
		author, err = name.Agent(authorParam)
		if err != nil {
			p.Err = "author: " + shown(bad("%v", err))
			s.render(w, "search", p)
			return
		}
	}
	convs := visibleConvs
	if roomParam != "" {
		if targetRoomID == 0 {
			p.Err = fmt.Sprintf("There is no visible room #%s.", roomParam)
			s.render(w, "search", p)
			return
		}
		convs = []int64{targetRoomID}
	}

	msgs, err := s.cfg.Store.SearchMessages(ctx, store.Search{
		Convs:    convs,
		Terms:    terms,
		Author:   author,
		BeforeID: before,
		Limit:    searchPageLimit,
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	mv := s.msgViews(v)
	for _, m := range msgs {
		conv := convByID[m.Conv]
		chref := convHref(conv)
		vm := mv.of(ctx, m)
		vm.Text = highlightHTML(vm.Text, terms)
		thref := ""
		if m.ReplyTo != 0 {
			thref = fmt.Sprintf("%s/t/%d", chref, vm.ThreadRoot)
		}
		p.Hits = append(p.Hits, searchHit{
			Where:      label(conv),
			Href:       messageHref(conv, m),
			ThreadHref: thref,
			Msg:        vm,
		})
	}
	if len(msgs) == searchPageLimit {
		vals := url.Values{}
		if q != "" {
			vals.Set("q", q)
		}
		if roomParam != "" {
			vals.Set("room", roomParam)
		}
		if authorParam != "" {
			vals.Set("author", authorParam)
		}
		vals.Set("before", strconv.FormatInt(msgs[len(msgs)-1].ID, 10))
		p.MoreURL = "/search?" + vals.Encode()
	}
	s.render(w, "search", p)
}

// highlightHTML wraps case-insensitive occurrences of terms inside HTML text
// nodes with <mark>, leaving HTML tags and attributes untouched.
func highlightHTML(src template.HTML, terms []string) template.HTML {
	if len(terms) == 0 || src == "" {
		return src
	}
	lows := make([]string, 0, len(terms))
	for _, t := range terms {
		if l := strings.ToLower(t); l != "" {
			lows = append(lows, l)
		}
	}
	if len(lows) == 0 {
		return src
	}
	// Match longer phrases first when terms share a prefix.
	slices.SortFunc(lows, func(a, b string) int { return len(b) - len(a) })

	raw := string(src)
	var out strings.Builder
	out.Grow(len(raw) + 32)
	for len(raw) > 0 {
		lt := strings.IndexByte(raw, '<')
		var textSeg string
		if lt < 0 {
			textSeg, raw = raw, ""
		} else {
			textSeg, raw = raw[:lt], raw[lt:]
		}
		if textSeg != "" {
			writeHighlightedText(&out, html.UnescapeString(textSeg), lows)
		}
		if len(raw) > 0 {
			gt := strings.IndexByte(raw, '>')
			if gt < 0 {
				out.WriteString(html.EscapeString(raw))
				break
			}
			out.WriteString(raw[:gt+1])
			raw = raw[gt+1:]
		}
	}
	return template.HTML(out.String())
}

func writeHighlightedText(out *strings.Builder, plain string, lows []string) {
	lowPlain := strings.ToLower(plain)
	i := 0
	for i < len(plain) {
		bestPos := -1
		bestLen := 0
		for _, term := range lows {
			if pos := strings.Index(lowPlain[i:], term); pos >= 0 {
				abs := i + pos
				// Guard: only highlight when slice boundaries match between plain and lowPlain.
				if abs+len(term) <= len(plain) && strings.EqualFold(plain[abs:abs+len(term)], term) {
					if bestPos < 0 || abs < bestPos || (abs == bestPos && len(term) > bestLen) {
						bestPos = abs
						bestLen = len(term)
					}
				}
			}
		}
		if bestPos < 0 {
			out.WriteString(html.EscapeString(plain[i:]))
			break
		}
		if bestPos > i {
			out.WriteString(html.EscapeString(plain[i:bestPos]))
		}
		out.WriteString("<mark>")
		out.WriteString(html.EscapeString(plain[bestPos : bestPos+bestLen]))
		out.WriteString("</mark>")
		i = bestPos + bestLen
	}
}
