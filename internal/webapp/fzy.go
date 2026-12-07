package webapp

import (
	"math"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	fzyGapLeading  = -0.005
	fzyGapTrailing = -0.005
	fzyGapInner    = -0.01
	fzyMatchConsec = 1.0
	fzyNameBonus   = 0.5
	fzyExactBonus  = 2.0
	fzyTypoPenalty = 1.0
	fzyTypoRows    = 5
	fzyMinTypoLen  = 5
)

var fzyBonus = [5]float64{0, 0.9, 0.8, 0.6, 0.7}

// fzyRange is a half-open [start, end) highlight span in UTF-16 code units
// matching JavaScript String.prototype.slice indices in frontend/src/lib/fuzzy.ts.
type fzyRange = [2]int

type fzyPrepared struct {
	label    string
	labelLen int // UTF-16 code-unit length for tie-breaking
	text     []rune
	bonus    []uint8
	name     int // rune index where last path segment starts
	base     string
	stem     string
	mask     uint32
	nameMask uint32
	from     []int // nil when 1:1 with UTF-16 code units (ASCII / single-unit NFC)
	to       []int
}

func isFzyJoinRune(r rune) bool {
	return unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r) || unicode.Is(unicode.Me, r) ||
		(r >= 0x1160 && r <= 0x11FF) || (r >= 0xD7B0 && r <= 0xD7FF)
}

func utf16RuneLen(r rune) int {
	if n := utf16.RuneLen(r); n > 0 {
		return n
	}
	return 1
}

func fzyBitOf(r rune) uint32 {
	if r >= 'a' && r <= 'z' {
		return 1 << uint(r-'a')
	}
	if r >= '0' && r <= '9' {
		return 1 << 26
	}
	return 0
}

func fzyMaskOf(rs []rune) uint32 {
	var m uint32
	for _, r := range rs {
		m |= fzyBitOf(r)
	}
	return m
}

func fzyBonusClass(prev, c rune) uint8 {
	if prev == '/' {
		return 1
	}
	if prev == '-' || prev == '_' || prev == ' ' {
		return 2
	}
	if prev == '.' {
		return 3
	}
	if prev >= 'a' && prev <= 'z' && c >= 'A' && c <= 'Z' {
		return 4
	}
	return 0
}

func isASCIIStr(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func fzyFold(s string) (text []rune, cased []rune, from, to []int, labelU16Len int) {
	if isASCIIStr(s) {
		n := len(s)
		text = make([]rune, n)
		cased = make([]rune, n)
		for i := 0; i < n; i++ {
			b := s[i]
			cased[i] = rune(b)
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			text[i] = rune(b)
		}
		return text, cased, nil, nil, n
	}

	// Non-ASCII: segment into grapheme-like combining/Jamo clusters, normalize
	// each cluster to NFC, and track UTF-16 code unit spans back to s.
	u16Pos := 0
	for i := 0; i < len(s); {
		r, sz := utf8.DecodeRuneInString(s[i:])
		j := i + sz
		cluLen := utf16RuneLen(r)
		for j < len(s) {
			nr, nsz := utf8.DecodeRuneInString(s[j:])
			if !isFzyJoinRune(nr) {
				break
			}
			cluLen += utf16RuneLen(nr)
			j += nsz
		}
		chunk := s[i:j]
		nStr := norm.NFC.String(chunk)
		nRunes := []rune(nStr)
		one := len([]rune(chunk)) == 1 && len(nRunes) == 1 && cluLen == 1
		for _, nr := range nRunes {
			lr := unicode.ToLower(nr)
			if utf16RuneLen(lr) != utf16RuneLen(nr) {
				lr = nr
			}
			text = append(text, lr)
			cased = append(cased, nr)
			from = append(from, u16Pos)
			if one {
				to = append(to, u16Pos+1)
			} else {
				to = append(to, u16Pos+cluLen)
			}
		}
		u16Pos += cluLen
		i = j
	}
	return text, cased, from, to, u16Pos
}

func prepareFzy(label string) fzyPrepared {
	text, cased, from, to, u16Len := fzyFold(label)
	name := 0
	for i := len(text) - 1; i >= 0; i-- {
		if text[i] == '/' {
			name = i + 1
			break
		}
	}
	bonus := make([]uint8, len(text))
	var mask, nameMask uint32
	prev := '/'
	for j := 0; j < len(text); j++ {
		c := cased[j]
		bonus[j] = fzyBonusClass(prev, c)
		prev = c
		bit := fzyBitOf(text[j])
		mask |= bit
		if j >= name {
			nameMask |= bit
		}
	}
	base := string(text[name:])
	stem := base
	if dot := strings.LastIndexByte(base, '.'); dot > 0 {
		stem = base[:dot]
	}
	return fzyPrepared{
		label:    label,
		labelLen: u16Len,
		text:     text,
		bonus:    bonus,
		name:     name,
		base:     base,
		stem:     stem,
		mask:     mask,
		nameMask: nameMask,
		from:     from,
		to:       to,
	}
}

type fzyToken struct {
	text  []rune
	mask  uint32
	drops []fzyDrop
}

type fzyDrop struct {
	text []rune
	mask uint32
}

type fzyQuery struct {
	whole  string
	tokens []fzyToken
}

func parseFzyQuery(q string) (fzyQuery, bool) {
	whole := strings.TrimSpace(strings.ToLower(norm.NFC.String(q)))
	if whole == "" {
		return fzyQuery{}, false
	}
	fields := strings.Fields(whole)
	tokens := make([]fzyToken, 0, len(fields))
	for _, f := range fields {
		rs := []rune(f)
		var drops []fzyDrop
		if len(rs) >= fzyMinTypoLen {
			seen := make(map[string]struct{}, len(rs))
			for k := range rs {
				dr := make([]rune, 0, len(rs)-1)
				dr = append(dr, rs[:k]...)
				dr = append(dr, rs[k+1:]...)
				ds := string(dr)
				if _, ok := seen[ds]; !ok {
					seen[ds] = struct{}{}
					drops = append(drops, fzyDrop{text: dr, mask: fzyMaskOf(dr)})
				}
			}
		}
		tokens = append(tokens, fzyToken{
			text:  rs,
			mask:  fzyMaskOf(rs),
			drops: drops,
		})
	}
	return fzyQuery{whole: whole, tokens: tokens}, true
}

func fzyIndexOfRune(hay []rune, needle rune, start int) int {
	for i := start; i < len(hay); i++ {
		if hay[i] == needle {
			return i
		}
	}
	return -1
}

func fzyLastIndexOfRune(hay []rune, needle rune, endExclusive int) int {
	for i := endExclusive - 1; i >= 0; i-- {
		if hay[i] == needle {
			return i
		}
	}
	return -1
}

func fzyHasMatch(tok, text []rune, from int, lo []int) bool {
	j := from
	for i, tc := range tok {
		j = fzyIndexOfRune(text, tc, j)
		if j == -1 {
			return false
		}
		lo[i] = j
		j++
	}
	return true
}

func fzyDP(tok []rune, p *fzyPrepared, from int, lo []int, rowsBuf *[]float64) float64 {
	n := len(tok)
	m := len(p.text) - from
	if n == m {
		return math.Inf(1)
	}
	if n == 1 {
		best := math.Inf(-1)
		qc := tok[0]
		for j := lo[0]; j != -1; j = fzyIndexOfRune(p.text, qc, j+1) {
			b := fzyBonus[p.bonus[j]]
			if b > best {
				best = b
			}
		}
		return best + fzyGapTrailing*float64(m-1)
	}
	if cap(*rowsBuf) < 4*m {
		*rowsBuf = make([]float64, max(4*m, 1024))
	} else {
		*rowsBuf = (*rowsBuf)[:4*m]
	}
	r := *rowsBuf
	lastD, lastM, curD, curM := 0, m, 2*m, 3*m
	for i := 0; i < n; i++ {
		qc := tok[i]
		gap := fzyGapInner
		if i == n-1 {
			gap = fzyGapTrailing
		}
		prev := math.Inf(-1)
		for j := lo[i] - from; j < m; j++ {
			if qc == p.text[from+j] {
				s := math.Inf(-1)
				if i == 0 {
					s = float64(j)*fzyGapLeading + fzyBonus[p.bonus[from+j]]
				} else if j > 0 {
					a := r[lastM+j-1] + fzyBonus[p.bonus[from+j]]
					b := r[lastD+j-1] + fzyMatchConsec
					if a >= b {
						s = a
					} else {
						s = b
					}
				}
				r[curD+j] = s
				if s >= prev+gap {
					prev = s
				} else {
					prev = prev + gap
				}
				r[curM+j] = prev
			} else {
				r[curD+j] = math.Inf(-1)
				prev = prev + gap
				r[curM+j] = prev
			}
		}
		lastD, curD = curD, lastD
		lastM, curM = curM, lastM
	}
	return r[lastM+m-1]
}

func fzyPositions(tok []rune, p *fzyPrepared, from int, pos *[]int) float64 {
	n := len(tok)
	m := len(p.text) - from
	if n == m {
		for i := 0; i < n; i++ {
			*pos = append(*pos, from+i)
		}
		return math.Inf(1)
	}
	D := make([]float64, n*m)
	M := make([]float64, n*m)
	for i := 0; i < n; i++ {
		qc := tok[i]
		gap := fzyGapInner
		if i == n-1 {
			gap = fzyGapTrailing
		}
		prev := math.Inf(-1)
		for j := 0; j < m; j++ {
			k := i*m + j
			if qc == p.text[from+j] {
				s := math.Inf(-1)
				if i == 0 {
					s = float64(j)*fzyGapLeading + fzyBonus[p.bonus[from+j]]
				} else if j > 0 {
					a := M[k-m-1] + fzyBonus[p.bonus[from+j]]
					b := D[k-m-1] + fzyMatchConsec
					if a >= b {
						s = a
					} else {
						s = b
					}
				}
				D[k] = s
				if s >= prev+gap {
					prev = s
				} else {
					prev = prev + gap
				}
				M[k] = prev
			} else {
				D[k] = math.Inf(-1)
				prev = prev + gap
				M[k] = prev
			}
		}
	}
	out := make([]int, n)
	required := false
	j := m - 1
	for i := n - 1; i >= 0; i-- {
		for ; j >= 0; j-- {
			k := i*m + j
			if !math.IsInf(D[k], -1) && (required || D[k] == M[k]) {
				required = i > 0 && j > 0 && M[k] == D[k-m-1]+fzyMatchConsec
				out[i] = from + j
				j--
				break
			}
		}
	}
	*pos = append(*pos, out...)
	return M[n*m-1]
}

func fzyScoreToken(tok []rune, mask uint32, p *fzyPrepared, nameOnly bool, lo []int, rowsBuf *[]float64, pos *[]int) float64 {
	if (mask & ^p.mask) != 0 {
		return math.Inf(-1)
	}
	if (mask & ^p.nameMask) == 0 && fzyHasMatch(tok, p.text, p.name, lo) {
		if pos != nil {
			return fzyPositions(tok, p, p.name, pos) + fzyNameBonus
		}
		return fzyDP(tok, p, p.name, lo, rowsBuf) + fzyNameBonus
	}
	if nameOnly || !fzyHasMatch(tok, p.text, 0, lo) {
		return math.Inf(-1)
	}
	if pos != nil {
		return fzyPositions(tok, p, 0, pos)
	}
	return fzyDP(tok, p, 0, lo, rowsBuf)
}

func fzyNearMatch(tok, text []rune, from int, suffix []int) bool {
	n := len(tok)
	suffix[n] = len(text)
	i := n - 1
	for ; i >= 0; i-- {
		at := -1
		if suffix[i+1] > from {
			at = fzyLastIndexOfRune(text, tok[i], suffix[i+1])
		}
		if at < from {
			break
		}
		suffix[i] = at
	}
	for ; i >= 0; i-- {
		suffix[i] = -1
	}
	j := from
	for k := 0; k < n; k++ {
		if suffix[k+1] >= j {
			return true
		}
		idx := fzyIndexOfRune(text, tok[k], j)
		if idx < 0 {
			return false
		}
		j = idx + 1
	}
	return true
}

func fzyScoreTypo(t fzyToken, p *fzyPrepared, nameOnly bool, lo, suffix []int, rowsBuf *[]float64, pos *[]int) float64 {
	start := 0
	if nameOnly {
		start = p.name
	}
	if !fzyNearMatch(t.text, p.text, start, suffix) {
		return math.Inf(-1)
	}
	best := math.Inf(-1)
	bestDrop := -1
	for k, d := range t.drops {
		s := fzyScoreToken(d.text, d.mask, p, nameOnly, lo, rowsBuf, nil)
		if s > best {
			best = s
			bestDrop = k
		}
	}
	if bestDrop < 0 {
		return math.Inf(-1)
	}
	if pos != nil {
		fzyScoreToken(t.drops[bestDrop].text, t.drops[bestDrop].mask, p, nameOnly, lo, rowsBuf, pos)
	}
	return best - fzyTypoPenalty
}

func fzyScoreLabel(q fzyQuery, p *fzyPrepared, nameOnly, typo bool, lo, suffix []int, rowsBuf *[]float64, pos *[]int) float64 {
	total := 0.0
	forgiven := false
	for _, t := range q.tokens {
		s := fzyScoreToken(t.text, t.mask, p, nameOnly, lo, rowsBuf, pos)
		if math.IsInf(s, -1) && typo && !forgiven {
			targetMask := p.mask
			if nameOnly {
				targetMask = p.nameMask
			}
			missing := t.mask & ^targetMask
			if (missing & (missing - 1)) == 0 {
				s = fzyScoreTypo(t, p, nameOnly, lo, suffix, rowsBuf, pos)
			}
			forgiven = true
		}
		if math.IsInf(s, -1) {
			return math.Inf(-1)
		}
		total += s
	}
	if typo && !forgiven {
		return math.Inf(-1)
	}
	if q.whole == p.stem || q.whole == p.base {
		total += fzyExactBonus
	}
	return total
}

type fzyHit struct {
	index  int
	score  float64
	ranges []fzyRange
}

type fzyTop struct {
	idx   []int
	score []float64
	limit int
	items []fzyPrepared
}

func newFzyTop(limit int, items []fzyPrepared) *fzyTop {
	return &fzyTop{limit: limit, items: items}
}

func (t *fzyTop) better(s float64, i, k int) bool {
	existing := t.score[k]
	if s != existing {
		return s > existing
	}
	a, b := t.items[i].labelLen, t.items[t.idx[k]].labelLen
	if a != b {
		return a < b
	}
	return t.items[i].label < t.items[t.idx[k]].label
}

func (t *fzyTop) add(i int, s float64) {
	if t.limit <= 0 {
		return
	}
	k := len(t.idx)
	if k == t.limit && !t.better(s, i, k-1) {
		return
	}
	for k > 0 && t.better(s, i, k-1) {
		k--
	}
	t.idx = append(t.idx, 0)
	t.score = append(t.score, 0)
	copy(t.idx[k+1:], t.idx[k:])
	copy(t.score[k+1:], t.score[k:])
	t.idx[k] = i
	t.score[k] = s
	if len(t.idx) > t.limit {
		t.idx = t.idx[:t.limit]
		t.score = t.score[:t.limit]
	}
}

func fzyToRanges(pos []int, p *fzyPrepared) []fzyRange {
	if len(pos) == 0 {
		return []fzyRange{}
	}
	sort.Ints(pos)
	out := make([]fzyRange, 0, len(pos))
	for _, i := range pos {
		a, b := i, i+1
		if p.from != nil {
			a, b = p.from[i], p.to[i]
		}
		if len(out) > 0 && a <= out[len(out)-1][1] {
			if b > out[len(out)-1][1] {
				out[len(out)-1][1] = b
			}
		} else {
			out = append(out, fzyRange{a, b})
		}
	}
	return out
}

// fzySearch ranks labels against query using the exact scoring rules of
// frontend/src/lib/fuzzy.ts.
func fzySearch(query string, labels []string, limit int, nameOnly bool) ([]fzyHit, int) {
	q, ok := parseFzyQuery(query)
	if !ok || len(labels) == 0 || limit <= 0 {
		return nil, 0
	}
	items := make([]fzyPrepared, len(labels))
	for i, lbl := range labels {
		items[i] = prepareFzy(lbl)
	}
	maxTok := 1
	hasDrops := false
	for _, tok := range q.tokens {
		if len(tok.text) > maxTok {
			maxTok = len(tok.text)
		}
		if len(tok.drops) > 0 {
			hasDrops = true
		}
	}
	lo := make([]int, maxTok+1)
	suffix := make([]int, maxTok+2)
	var rowsBuf []float64

	clean := newFzyTop(limit, items)
	var missed []int
	found := 0
	for i := range items {
		s := fzyScoreLabel(q, &items[i], nameOnly, false, lo, suffix, &rowsBuf, nil)
		if math.IsInf(s, -1) {
			missed = append(missed, i)
		} else {
			found++
			clean.add(i, s)
		}
	}

	typoNameOnly := nameOnly || found > 0
	forgiven := newFzyTop(fzyTypoRows, items)
	if hasDrops {
		for _, i := range missed {
			s := fzyScoreLabel(q, &items[i], typoNameOnly, true, lo, suffix, &rowsBuf, nil)
			if !math.IsInf(s, -1) {
				forgiven.add(i, s)
			}
		}
	}

	merged := newFzyTop(limit, items)
	for k, idx := range clean.idx {
		merged.add(idx, clean.score[k])
	}
	best := math.Inf(-1)
	if found > 0 {
		best = clean.score[0]
	}
	typoRows := make(map[int]bool)
	for k, idx := range forgiven.idx {
		if forgiven.score[k] > best {
			typoRows[idx] = true
			merged.add(idx, forgiven.score[k])
		}
	}

	hits := make([]fzyHit, len(merged.idx))
	for k, idx := range merged.idx {
		var pos []int
		fzyScoreLabel(q, &items[idx], nameOnly || (typoRows[idx] && typoNameOnly), typoRows[idx], lo, suffix, &rowsBuf, &pos)
		sc := merged.score[k]
		if math.IsInf(sc, 1) {
			// encoding/json rejects +Inf; match frontend's finite ceiling (Palette.tsx 1e12).
			sc = 1e12
		} else if math.IsInf(sc, -1) || math.IsNaN(sc) {
			sc = -1e12
		}
		hits[k] = fzyHit{
			index:  idx,
			score:  sc,
			ranges: fzyToRanges(pos, &items[idx]),
		}
	}
	return hits, found + len(typoRows)
}

// ---- conflict path parsing (matches frontend/src/lib/conflict.ts) ----

var conflictPathRe = regexp.MustCompile(`\.bdrive-conflict-([A-Za-z0-9_-]{0,32})-(\d{8}T\d{6}Z)$`)

func parseConflictPath(p string) (original, device string, when time.Time, ok bool) {
	loc := conflictPathRe.FindStringSubmatchIndex(p)
	if loc == nil || loc[0] == 0 {
		return "", "", time.Time{}, false
	}
	original = p[:loc[0]]
	if strings.HasSuffix(original, "/") {
		return "", "", time.Time{}, false
	}
	device = p[loc[2]:loc[3]]
	stamp := p[loc[4]:loc[5]]
	parsed, err := time.Parse("20060102T150405Z", stamp)
	if err != nil {
		return "", "", time.Time{}, false
	}
	return original, device, parsed.UTC(), true
}

// isSystemName matches frontend/src/lib/treeview.ts:SYSTEM_FILE_PATTERNS.
func isSystemName(name string) bool {
	return strings.HasPrefix(name, ".") || name == "_lint.py"
}

// ---- wikilink extraction & 4-tier resolution (matches util.ts:149-167) ----

var wikiHrefRe = regexp.MustCompile(`href="wiki:([^"]*)"`)

// splitWikiFilePart extracts the file part of an Obsidian wikilink target
// before any #heading or ^block fragment, matching util.ts:splitWikiTarget.
func splitWikiFilePart(target string) string {
	if i := strings.IndexAny(target, "#^"); i >= 0 {
		return strings.TrimSpace(target[:i])
	}
	return strings.TrimSpace(target)
}

// extractWikiTargets returns the deduplicated non-empty file targets referenced
// via <a href="wiki:..."> in rendered markdown HTML.
func extractWikiTargets(htmlStr string) []string {
	if !strings.Contains(htmlStr, `href="wiki:`) {
		return nil
	}
	matches := wikiHrefRe.FindAllStringSubmatch(htmlStr, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		rawEscaped := unescapeHTMLAttr(m[1])
		decoded := rawEscaped
		if u, err := url.PathUnescape(rawEscaped); err == nil {
			decoded = u
		}
		filePart := splitWikiFilePart(decoded)
		if filePart == "" {
			continue
		}
		if _, ok := seen[filePart]; ok {
			continue
		}
		seen[filePart] = struct{}{}
		out = append(out, filePart)
	}
	return out
}

func unescapeHTMLAttr(s string) string {
	if !strings.ContainsRune(s, '&') {
		return s
	}
	return strings.NewReplacer(
		"&amp;", "&",
		"&lt;", "<",
		"&gt;", ">",
		"&quot;", `"`,
		"&#34;", `"`,
		"&#39;", `'`,
		"&#x27;", `'`,
	).Replace(s)
}

const wikiAmbiguousSentinel = "\x00AMBIGUOUS"

func addWikiKey(m map[string]string, key, filePath string) {
	prev, exists := m[key]
	if !exists {
		m[key] = filePath
	} else if prev != wikiAmbiguousSentinel && prev != filePath {
		m[key] = wikiAmbiguousSentinel
	}
}

func addWikiEntry(m map[string]string, key, filePath string) {
	addWikiKey(m, key, filePath)
	if strings.HasSuffix(key, ".md") {
		addWikiKey(m, strings.TrimSuffix(key, ".md"), filePath)
	}
}

// resolveWikiTargetsFromPaths resolves targets using the exact 4-tier rules of
// frontend/src/util.ts:resolveWiki (lines 149-167).
func resolveWikiTargetsFromPaths(targets []string, candidatePaths []string) map[string]string {
	if len(targets) == 0 || len(candidatePaths) == 0 {
		return nil
	}
	exactRaw := make(map[string]string, len(candidatePaths)*2)
	exactBase := make(map[string]string, len(candidatePaths)*2)
	allASCII := true
	for _, p := range candidatePaths {
		if allASCII && !isASCIIStr(p) {
			allASCII = false
		}
		base := path.Base(p)
		addWikiEntry(exactRaw, strings.ToLower(p), p)
		addWikiEntry(exactBase, strings.ToLower(base), p)
	}
	byPath := exactRaw
	byBase := exactBase
	if !allASCII {
		byPath = make(map[string]string, len(candidatePaths)*2)
		byBase = make(map[string]string, len(candidatePaths)*2)
		for _, p := range candidatePaths {
			np := strings.ToLower(norm.NFC.String(p))
			nb := strings.ToLower(norm.NFC.String(path.Base(p)))
			addWikiEntry(byPath, np, p)
			addWikiEntry(byBase, nb, p)
		}
	}

	out := make(map[string]string)
	for _, target := range targets {
		raw := splitWikiFilePart(target)
		if raw == "" {
			continue
		}
		rawLower := strings.ToLower(raw)
		want := rawLower
		if !isASCIIStr(raw) {
			want = strings.ToLower(norm.NFC.String(raw))
		}
		if r1, ok := exactRaw[rawLower]; ok && r1 != wikiAmbiguousSentinel {
			out[target] = r1
			continue
		}
		if r2, ok := byPath[want]; ok {
			if r2 != wikiAmbiguousSentinel {
				out[target] = r2
			}
			continue
		}
		if r3, ok := exactBase[rawLower]; ok && r3 != wikiAmbiguousSentinel {
			out[target] = r3
			continue
		}
		if r4, ok := byBase[want]; ok && r4 != wikiAmbiguousSentinel {
			out[target] = r4
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
