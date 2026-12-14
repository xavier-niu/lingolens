package store

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ---------------------------------------------------------------- books

type Book struct {
	ID         string  `json:"id"`
	Title      string  `json:"title"`
	Format     string  `json:"format"`
	Content    string  `json:"content,omitempty"`
	Words      int     `json:"words"`
	Progress   float64 `json:"progress"`
	Pos        float64 `json:"pos"`
	CreatedAt  string  `json:"createdAt"`
	UpdatedAt  string  `json:"updatedAt"`
	LastReadAt string  `json:"lastReadAt"`
	// When the text deletes itself (its time to live runs out); "" = never.
	ExpiresAt string `json:"expiresAt"`
	// What the agent that saved it noted with it, to find it again (its
	// session id, say); "" for none and for the user's own texts.
	Note string `json:"note,omitempty"`
	// Tokens the AI model has read (afresh, and from its prompt cache) and
	// written for this text, in all.
	TokensIn     int `json:"tokensIn"`
	TokensCached int `json:"tokensCached"`
	TokensOut    int `json:"tokensOut"`
	// When the reader marked it to read later; "" = not marked.
	ReadLaterAt string `json:"readLaterAt"`
}

const MaxBookChars = 2_000_000 // a long novel

// MaxNoteChars is how long an agent's note on a text may be.
const MaxNoteChars = 500

// ValidateNote trims an agent's note and checks its length.
func ValidateNote(note string) (string, error) {
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > MaxNoteChars {
		return "", fmt.Errorf("the note is too long (at most %d characters)", MaxNoteChars)
	}
	return note, nil
}

var ErrTooLong = errors.New("the text is too long")

// AgentTTL is how long a text an agent adds stays, unless the user keeps it;
// adding to it starts the time again.
const AgentTTL = 30 * 24 * time.Hour

// MaxTTL is the longest time to live a text can be given.
const MaxTTL = 3650 * 24 * time.Hour

// expiry turns a time to live into the expires_at value; 0 is forever.
func expiry(ttl time.Duration) string {
	if ttl <= 0 {
		return ""
	}
	return time.Now().Add(ttl).UTC().Format(time.RFC3339)
}

// live keeps expired texts out of every read, before the sweep deletes them.
const live = `(expires_at = '' OR expires_at > strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))`

var (
	wordRe = regexp.MustCompile(`[A-Za-z]+(?:['’-][A-Za-z]+)*`)
	// Pictures aren't words: an <img> tag, or Markdown's ![alt](address).
	pictureRe = regexp.MustCompile(`<img\b[^>]*>|!\[(?:\\.|[^\]\\])*\]\((?:\\.|[^)\\])*\)`)
)

func CountWords(text string) int {
	return len(wordRe.FindAllStringIndex(pictureRe.ReplaceAllString(text, " "), -1))
}

var (
	mdStrong = []*regexp.Regexp{ // each one alone is a clear sign
		regexp.MustCompile(`(?m)^ {0,3}#{1,6}[ \t\x{a0}]+\S`),                                                // heading
		regexp.MustCompile("(?m)^ {0,3}(```|~~~)"),                                                           // code fence
		regexp.MustCompile(`(?m)^ {0,3}\|?[ \t]*:?-+:?[ \t]*(\|[ \t]*:?-+:?[ \t]*)+\|?[ \t]*$`),              // table rule
		regexp.MustCompile(`(?m)^ ?([-*+]|\d{1,3}[.)])[ \t]+\S[^\n]*\n[ \t]{2,}([-*+]|\d{1,3}[.)])[ \t]+\S`), // list in a list
		regexp.MustCompile(`(?m)^[ \t]*\S[^\n]*\n {0,3}={3,}[ \t]*$`),                                        // heading underlined with ===
		regexp.MustCompile(`(?m)(^|[^\w*])\*\*[^\s*]([^*\n]*[^\s*])?\*\*`),                                   // **bold**
		regexp.MustCompile(`\[[^\]\n]*\]\([^)\s]*[/.#:][^)\s]*([ \t]+("[^"\n]*"|'[^'\n]*'))?\)`),             // link or image
	}
	mdWeak = []*regexp.Regexp{ // common in plain text too; they only count together
		regexp.MustCompile(`(?m)^[ \t]*([-*+]|\d{1,3}[.)])[ \t]+\S`),               // list item
		regexp.MustCompile(`(?m)^ {0,3}>[ \t]?\S`),                                 // quote
		regexp.MustCompile("`[^`\n]+`"),                                            // code span
		regexp.MustCompile(`(?m)(^|[^\w*])\*[^\s*]([^*\n]*[^\s*])?\*`),             // *italic*
		regexp.MustCompile(`(?m)(^|[^\w_])__?[^\s_]([^_\n]*[^\s_])?__?($|[^\w_])`), // _italic_, __bold__
		regexp.MustCompile(`~~[^\s~]([^~\n]*[^\s~])?~~`),                           // ~~struck~~
		regexp.MustCompile(`\[[^\]\n]+\]\[[^\]\n]*\]`),                             // [reference link][1]
		regexp.MustCompile(`(?m)^ {0,3}\[[^\]\n]+\]:[ \t]*\S`),                     // [1]: its address
	}
)

var (
	mdIndented  = regexp.MustCompile(`(^|\n[ \t]*\n)( {4,}|\t)\S`) // Markdown shows it as code
	blockStart  = regexp.MustCompile(`^([-*+]|\d{1,3}[.)]|#{1,6}|>)([ \t]|$)`)
	sentenceEnd = regexp.MustCompile(`[.!?:;]["'”’)\]]*$`)
)

// DetectFormat guesses whether pasted text is Markdown. web/ui/src/lib/library.js
// (markdownScore) applies the same rules when the app saves a pasted text and
// for the note in the dialog. Markup that plain text hardly ever has (a
// heading, **bold**, a link, a list in a list) is enough on its own; the rest
// only counts together, since Markdown joins the single line breaks plain
// text keeps. Text wrapped at a fixed width counts a little: joining its
// lines loses nothing (unless it has an indented block to show as code).
func DetectFormat(content string) string {
	if len(content) > 200_000 {
		content = content[:200_000]
	}
	content = strings.ReplaceAll(strings.ReplaceAll(content, "\r\n", "\n"), "\r", "\n")
	score := 0
	for _, re := range mdStrong {
		if re.MatchString(content) {
			score += 3
		}
	}
	for _, re := range mdWeak {
		score += min(2, len(re.FindAllStringIndex(content, 2)))
	}
	if wrapWidth(content) > 0 && !mdIndented.MatchString(content) {
		score++
	}
	if score >= 3 {
		return "markdown"
	}
	return "text"
}

// wrapWidth finds the width text was wrapped at when its line breaks are
// only where a line ran out of room (copied from a terminal or an email, or
// a Project Gutenberg book), or 0 when they mean something (a poem, an
// address, a paragraph per line): at least 2 breaks, and half of them, fall
// mid-sentence where the next word wouldn't have fit. The web app's
// wrapWidth (web/ui/src/lib/library.js) is the same, and the reader joins
// those lines back into paragraphs.
func wrapWidth(text string) int {
	lines := strings.Split(text, "\n")
	width := 0
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t")
		width = max(width, utf8.RuneCountInString(lines[i]))
	}
	if width < 50 {
		return 0
	}
	breaks, wrapped := 0, 0
	for i := 0; i+1 < len(lines); i++ {
		next := strings.TrimLeft(lines[i+1], " \t")
		if strings.TrimSpace(lines[i]) == "" || next == "" || blockStart.MatchString(next) {
			continue
		}
		breaks++
		word := next
		if j := strings.IndexAny(next, " \t"); j >= 0 {
			word = next[:j]
		}
		if !sentenceEnd.MatchString(lines[i]) && utf8.RuneCountInString(lines[i])+1+utf8.RuneCountInString(word) > width {
			wrapped++
		}
	}
	if wrapped >= 2 && wrapped*2 >= breaks {
		return width
	}
	return 0
}

// DeriveTitle takes the first non-empty line, trimmed to about 60 characters.
func DeriveTitle(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(line, "#>*- \t"))
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) <= 60 {
			return line
		}
		r := []rune(line)[:60]
		cut := string(r)
		if i := strings.LastIndex(cut, " "); i > 30 {
			cut = cut[:i]
		}
		return cut + "…"
	}
	return "Untitled"
}

func ValidateBook(title, format, content string) (string, string, error) {
	if strings.TrimSpace(content) == "" {
		return "", "", errors.New("the text is empty")
	}
	if utf8.RuneCountInString(content) > MaxBookChars {
		return "", "", ErrTooLong
	}
	if format != "text" && format != "markdown" {
		format = DetectFormat(content)
	}
	title = strings.TrimSpace(title)
	if title == "" {
		title = DeriveTitle(content)
	}
	if utf8.RuneCountInString(title) > 200 {
		title = string([]rune(title)[:200])
	}
	return title, format, nil
}

const bookCols = `id, title, format, words, progress, pos, created_at, updated_at, last_read_at, expires_at, note, tokens_in, tokens_cached, tokens_out, read_later_at`

func scanBook(row interface{ Scan(...any) error }, withContent bool) (*Book, error) {
	var b Book
	dest := []any{&b.ID, &b.Title, &b.Format, &b.Words, &b.Progress, &b.Pos, &b.CreatedAt, &b.UpdatedAt, &b.LastReadAt, &b.ExpiresAt, &b.Note, &b.TokensIn, &b.TokensCached, &b.TokensOut, &b.ReadLaterAt}
	if withContent {
		dest = append(dest, &b.Content)
	}
	if err := row.Scan(dest...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &b, nil
}

// ListBooks returns the user's books without their content, most recently used first.
func (s *Store) ListBooks(ctx context.Context, userID int64) ([]Book, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+bookCols+` FROM books WHERE user_id = ? AND `+live+`
		ORDER BY COALESCE(NULLIF(last_read_at, ''), updated_at) DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Book{}
	for rows.Next() {
		b, err := scanBook(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

func (s *Store) GetBook(ctx context.Context, userID int64, id string) (*Book, error) {
	return scanBook(s.db.QueryRowContext(ctx, `SELECT `+bookCols+`, content FROM books WHERE user_id = ? AND id = ? AND `+live, userID, id), true)
}

// BookTokens is what the AI model has spent on a book, in tokens.
type BookTokens struct {
	Input  int `json:"input"`  // read afresh
	Cached int `json:"cached"` // read from the provider's prompt cache
	Output int `json:"output"` // written
}

// AddBookTokens adds what a model call for the book cost and returns the
// book's new totals. It leaves updated_at alone: the text didn't change.
func (s *Store) AddBookTokens(ctx context.Context, userID int64, id string, add BookTokens) (*BookTokens, error) {
	var t BookTokens
	err := s.db.QueryRowContext(ctx, `UPDATE books SET tokens_in = tokens_in + ?, tokens_cached = tokens_cached + ?, tokens_out = tokens_out + ?
		WHERE user_id = ? AND id = ? RETURNING tokens_in, tokens_cached, tokens_out`,
		add.Input, add.Cached, add.Output, userID, id).Scan(&t.Input, &t.Cached, &t.Output)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *Store) CreateBook(ctx context.Context, userID int64, title, format, content string) (*Book, error) {
	return s.createBook(ctx, userID, title, format, content, "", "", "", 0)
}

// CreateBookRef creates a book; `ref` is the creating device's own id for it (from
// a text added offline). Creating again with the same ref returns the first book.
func (s *Store) CreateBookRef(ctx context.Context, userID int64, title, format, content, ref string) (*Book, error) {
	return s.createBook(ctx, userID, title, format, content, ref, "", "", 0)
}

// CreateAgentBook creates a book for one of the user's agents, which may later
// add to it (AppendAgentBook), with the agent's note on it (see Book.Note). It
// deletes itself after ttl (0: never).
func (s *Store) CreateAgentBook(ctx context.Context, userID int64, title, format, content, note string, ttl time.Duration) (*Book, error) {
	return s.createBook(ctx, userID, title, format, content, "", originAgent, note, ttl)
}

const originAgent = "agent"

func (s *Store) createBook(ctx context.Context, userID int64, title, format, content, ref, origin, note string, ttl time.Duration) (*Book, error) {
	title, format, err := ValidateBook(title, format, content)
	if err != nil {
		return nil, err
	}
	if note, err = ValidateNote(note); err != nil {
		return nil, err
	}
	if len(ref) > 64 {
		return nil, errors.New("the client reference is too long")
	}
	if ref != "" {
		var id string
		err := s.db.QueryRowContext(ctx, `SELECT id FROM books WHERE user_id = ? AND client_ref = ? AND `+live, userID, ref).Scan(&id)
		if err == nil {
			return s.GetBook(ctx, userID, id)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	id, ts := randomHex(8), now()
	_, err = s.db.ExecContext(ctx, `INSERT INTO books (id, user_id, title, format, content, words, created_at, updated_at, client_ref, origin, expires_at, note)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, userID, title, format, content, CountWords(content), ts, ts, ref, origin, expiry(ttl), note)
	if err != nil {
		return nil, err
	}
	return s.GetBook(ctx, userID, id)
}

// UpdateBook replaces title and content. A rewritten text starts over at 0%;
// one only added to at the end keeps the reader's place and progress, now a
// smaller share of the longer text. An empty format keeps the current one.
func (s *Store) UpdateBook(ctx context.Context, userID int64, id, title, format, content string) (*Book, error) {
	old, err := s.GetBook(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	if format == "" {
		format = old.Format
	}
	title, format, err = ValidateBook(title, format, content)
	if err != nil {
		return nil, err
	}
	progress, pos := old.Progress, old.Pos
	if content != old.Content {
		share, _ := keptShare(old.Content, content) // 0 when rewritten
		progress, pos = progress*share, pos*share
	}
	_, err = s.db.ExecContext(ctx, `UPDATE books SET title = ?, format = ?, content = ?, words = ?, progress = ?, pos = ?, updated_at = ?
		WHERE user_id = ? AND id = ?`, title, format, content, CountWords(content), progress, pos, now(), userID, id)
	if err != nil {
		return nil, err
	}
	return s.GetBook(ctx, userID, id)
}

// ListAgentBooks returns the texts the user's agents added, without their
// content, most recently changed first; with a note, only those whose note
// contains it.
func (s *Store) ListAgentBooks(ctx context.Context, userID int64, note string) ([]Book, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+bookCols+` FROM books WHERE user_id = ? AND origin = ? AND `+live+` AND `+noteHas+`
		ORDER BY updated_at DESC, rowid DESC`, userID, originAgent, note, note)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Book{}
	for rows.Next() {
		b, err := scanBook(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

// noteHas keeps the texts whose note contains the given text (twice: "" keeps
// all). instr, not LIKE: a note is matched as written, % and _ included.
const noteHas = `(? = '' OR instr(note, ?) > 0)`

// ListAgentBooksPage returns up to limit texts agents added (with a note, those
// whose note contains it), without their content, most recently changed first, starting after the one changed at
// afterUpdated with id afterID (both empty for the first page), and whether
// more follow. Paging by the last text shown, not by a count, so a text
// changed between pages doesn't make another one show twice or not at all.
func (s *Store) ListAgentBooksPage(ctx context.Context, userID int64, note, afterUpdated, afterID string, limit int) ([]Book, bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+bookCols+` FROM books WHERE user_id = ? AND origin = ? AND `+live+` AND `+noteHas+`
		AND (? = '' OR updated_at < ? OR (updated_at = ? AND id < ?))
		ORDER BY updated_at DESC, id DESC LIMIT ?`,
		userID, originAgent, note, note, afterUpdated, afterUpdated, afterUpdated, afterID, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []Book{}
	for rows.Next() {
		b, err := scanBook(rows, false)
		if err != nil {
			return nil, false, err
		}
		out = append(out, *b)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// CountAgentBooks counts the texts agents added (with a note, those whose note
// contains it).
func (s *Store) CountAgentBooks(ctx context.Context, userID int64, note string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM books WHERE user_id = ? AND origin = ? AND `+live+` AND `+noteHas,
		userID, originAgent, note, note).Scan(&n)
	return n, err
}

// AgentSeparator goes between a text and what an agent adds to it: a
// horizontal rule in Markdown.
const AgentSeparator = "\n\n---\n\n"

// GetAgentBook returns a text an agent added, with its content; the user's
// own texts are ErrNotFound.
func (s *Store) GetAgentBook(ctx context.Context, userID int64, id string) (*Book, error) {
	return scanBook(s.db.QueryRowContext(ctx, `SELECT `+bookCols+`, content FROM books
		WHERE user_id = ? AND id = ? AND origin = ? AND `+live, userID, id, originAgent), true)
}

// AppendAgentBook adds more to the end of a text an agent added, after a
// separator line, and starts its time to live again. Texts the user added
// themselves are ErrNotFound. The reading position and progress keep pointing
// at the same place, now a smaller share of the longer text.
func (s *Store) AppendAgentBook(ctx context.Context, userID int64, id, more string, note *string) (*Book, error) {
	more = strings.TrimSpace(more)
	if more == "" {
		return nil, errors.New("the text is empty")
	}
	return s.changeAgentBook(ctx, userID, id, note, func(b *Book) error {
		content := strings.TrimRightFunc(b.Content, unicode.IsSpace)
		next := content + AgentSeparator + more
		if utf8.RuneCountInString(next) > MaxBookChars {
			return ErrTooLong
		}
		share, _ := keptShare(content, next)
		b.Content, b.Progress, b.Pos = next, b.Progress*share, b.Pos*share
		return nil
	})
}

// keptShare reports whether next only adds to the end of old and, if so, the
// share of next that old takes up. Scaling the reading place and progress by
// it keeps them pointing at the same spot.
func keptShare(old, next string) (float64, bool) {
	old = strings.TrimRightFunc(old, unicode.IsSpace)
	if old == "" || !strings.HasPrefix(next, old) {
		return 0, false
	}
	return float64(utf8.RuneCountInString(old)) / float64(utf8.RuneCountInString(next)), true
}

// ReplaceAgentBook rewrites a text an agent added with new content, and a new
// title unless title is empty, and starts its time to live again. Texts the
// user added themselves are ErrNotFound. The reader stays at the same share of
// the text, which is the right place when only parts of it changed.
func (s *Store) ReplaceAgentBook(ctx context.Context, userID int64, id, title, format, content string, note *string) (*Book, error) {
	return s.changeAgentBook(ctx, userID, id, note, func(b *Book) error {
		if title == "" {
			title = b.Title
		}
		if format == "" {
			format = b.Format
		}
		var err error
		if title, format, err = ValidateBook(title, format, content); err != nil {
			return err
		}
		b.Title, b.Format, b.Content = title, format, content
		return nil
	})
}

// DeleteAgentBook deletes a text an agent added. Texts the user added
// themselves are ErrNotFound: only the user deletes those.
func (s *Store) DeleteAgentBook(ctx context.Context, userID int64, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM books WHERE user_id = ? AND id = ? AND origin = ? AND `+live, userID, id, originAgent)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// changeAgentBook loads a live text an agent added, lets change edit its
// title, format, content and reading place, gives it a new note unless note is
// nil, and saves it with a fresh updated_at and time to live.
func (s *Store) changeAgentBook(ctx context.Context, userID int64, id string, note *string, change func(*Book) error) (*Book, error) {
	var newNote string
	if note != nil {
		var err error
		if newNote, err = ValidateNote(*note); err != nil {
			return nil, err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	b, err := scanBook(tx.QueryRowContext(ctx, `SELECT `+bookCols+`, content FROM books
		WHERE user_id = ? AND id = ? AND origin = ? AND `+live, userID, id, originAgent), true)
	if err != nil {
		return nil, err
	}
	if err := change(b); err != nil {
		return nil, err
	}
	if note != nil {
		b.Note = newNote
	}
	// Devices refetch a text when its updated_at changes, so it always moves on,
	// even within the second of the last change.
	ts := now()
	if last, err := time.Parse(time.RFC3339, b.UpdatedAt); err == nil && ts <= b.UpdatedAt {
		ts = last.Add(time.Second).UTC().Format(time.RFC3339)
	}
	// A text with a time to live gets a fresh AgentTTL (never less than it had);
	// one the user keeps forever stays so.
	expires := b.ExpiresAt
	if renewed := expiry(AgentTTL); expires != "" && renewed > expires {
		expires = renewed
	}
	if _, err := tx.ExecContext(ctx, `UPDATE books SET title = ?, format = ?, content = ?, words = ?, progress = ?, pos = ?,
		updated_at = ?, expires_at = ?, note = ? WHERE user_id = ? AND id = ?`,
		b.Title, b.Format, b.Content, CountWords(b.Content), b.Progress, b.Pos, ts, expires, b.Note, userID, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetBook(ctx, userID, id)
}

// SetBookTTL sets when a text deletes itself: ttl from now, or never for 0.
func (s *Store) SetBookTTL(ctx context.Context, userID int64, id string, ttl time.Duration) (*Book, error) {
	if ttl < 0 || ttl > MaxTTL {
		return nil, errors.New("the time to keep the text must be between 1 day and 10 years, or forever")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE books SET expires_at = ? WHERE user_id = ? AND id = ? AND `+live, expiry(ttl), userID, id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return s.GetBook(ctx, userID, id)
}

// DeleteExpiredBooks deletes every text whose time to live has run out.
func (s *Store) DeleteExpiredBooks(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM books WHERE NOT `+live)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SetReadLater marks the book to read later (as of `at`, which can be in the
// past when a device syncs a mark made offline), or clears the mark. It
// leaves updated_at alone: the text didn't change.
func (s *Store) SetReadLater(ctx context.Context, userID int64, id string, later bool, at time.Time) error {
	ts := ""
	if later {
		if t := time.Now(); at.IsZero() || at.After(t) {
			at = t
		}
		ts = at.UTC().Format(time.RFC3339)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE books SET read_later_at = ? WHERE user_id = ? AND id = ?`, ts, userID, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SaveProgress records the reading position now; progress only ever increases.
func (s *Store) SaveProgress(ctx context.Context, userID int64, id string, pos, progress float64) error {
	return s.SaveProgressAt(ctx, userID, id, pos, progress, time.Now())
}

// SaveProgressAt records the reading position as of `at`, which can be in the past
// when a device syncs reading it did offline. Progress only ever increases; the
// position is kept only if nothing newer has been recorded (say, by another device).
func (s *Store) SaveProgressAt(ctx context.Context, userID int64, id string, pos, progress float64, at time.Time) error {
	clamp := func(v float64) float64 { return min(1, max(0, v)) }
	if t := time.Now(); at.IsZero() || at.After(t) {
		at = t
	}
	ts := at.UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `UPDATE books SET
		pos = CASE WHEN last_read_at <= ?1 THEN ?2 ELSE pos END,
		progress = MAX(progress, ?3),
		last_read_at = MAX(last_read_at, ?1)
		WHERE user_id = ?4 AND id = ?5`, ts, clamp(pos), clamp(progress), userID, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteBook(ctx context.Context, userID int64, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM books WHERE user_id = ? AND id = ?`, userID, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------------------------------------------------------------- known words

// The wordbook (saved words) is gone; its table stays, with what people saved,
// and goes with their account.

func (s *Store) ListKnown(ctx context.Context, userID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT lemma FROM known_words WHERE user_id = ? ORDER BY lemma`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) SetKnown(ctx context.Context, userID int64, lemma string, known bool) error {
	lemma = strings.ToLower(strings.TrimSpace(lemma))
	if lemma == "" || len(lemma) > 200 {
		return errors.New("invalid word")
	}
	var err error
	if known {
		_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO known_words (user_id, lemma) VALUES (?, ?)`, userID, lemma)
	} else {
		_, err = s.db.ExecContext(ctx, `DELETE FROM known_words WHERE user_id = ? AND lemma = ?`, userID, lemma)
	}
	return err
}

func (s *Store) ClearKnown(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM known_words WHERE user_id = ?`, userID)
	return err
}

// ---------------------------------------------------------------- model settings

// ErrKeyAgain is SaveProvider's answer to a new base URL (or kind of API)
// without the key to send there.
var ErrKeyAgain = errors.New("the base URL changed, so enter the API key again")

// ProviderConf is one of a user's saved models (no key): the preset it
// started from ("openrouter", "deepseek"…), a name (empty: the page shows
// "{preset}:{model}"), and how to reach it.
type ProviderConf struct {
	Preset  string `json:"preset"`
	Name    string `json:"name,omitempty"`
	Kind    string `json:"kind"`
	BaseURL string `json:"base_url"`
	Model   string `json:"model"`
	// Routing is how OpenRouter picks the provider serving the model.
	Routing *Routing `json:"routing,omitempty"`
	// Added is when it was saved first, which orders the list; empty for
	// those from before there could be several of one preset.
	Added string `json:"added,omitempty"`
}

// Routing is OpenRouter's choice among a model's providers: what to prefer
// (price, throughput or latency; "" for OpenRouter's own balance), which
// to try first, and which never to use, by their slugs.
type Routing struct {
	Sort   string   `json:"sort,omitempty"`
	Order  []string `json:"order,omitempty"`
	Ignore []string `json:"ignore,omitempty"`
}

// ModelSettings is what the browser may see: a user's saved models by ID,
// the default (Active: glosses and look-ups use it, and Ask AI unless told
// otherwise), and which have a key (never the keys). Saved is the model a
// save was for.
type ModelSettings struct {
	Active    string                  `json:"active"`
	Providers map[string]ProviderConf `json:"providers"`
	HasKey    map[string]bool         `json:"has_key"`
	Saved     string                  `json:"saved,omitempty"`
}

// MaxModels is how many models one user can save.
const MaxModels = 20

// ErrTooManyModels refuses a model past MaxModels.
var ErrTooManyModels = fmt.Errorf("you can save at most %d models; delete one first", MaxModels)

// A saved model's ID: one made by NewModelID, or, from before there could be
// several, its preset's name ("openrouter").
// ("active" names the one in use in the API's paths.)
var modelIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// NewModelID names a newly saved model.
func NewModelID() string {
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	return "m-" + hex.EncodeToString(b)
}

func (s *Store) loadModel(ctx context.Context, userID int64) (string, map[string]ProviderConf, map[string]string, error) {
	var active, providers string
	var sealed []byte
	err := s.db.QueryRowContext(ctx, `SELECT active, providers, sealed_keys FROM model_settings WHERE user_id = ?`, userID).
		Scan(&active, &providers, &sealed)
	confs, keys := map[string]ProviderConf{}, map[string]string{}
	if errors.Is(err, sql.ErrNoRows) {
		return "", confs, keys, nil
	}
	if err != nil {
		return "", nil, nil, err
	}
	_ = json.Unmarshal([]byte(providers), &confs)
	for id, c := range confs {
		if c.Preset == "" { // saved when the ID was the preset
			c.Preset = id
			confs[id] = c
		}
	}
	if len(sealed) > 0 {
		plain, err := s.sealer.open(sealed, userID)
		if err != nil {
			return "", nil, nil, errors.New("stored API keys can't be decrypted; was LINGOLENS_SECRET changed?")
		}
		_ = json.Unmarshal(plain, &keys)
	}
	return active, confs, keys, nil
}

func (s *Store) writeModel(ctx context.Context, userID int64, active string, confs map[string]ProviderConf, keys map[string]string) error {
	pj, _ := json.Marshal(confs)
	kj, _ := json.Marshal(keys)
	_, err := s.db.ExecContext(ctx, `INSERT INTO model_settings (user_id, active, providers, sealed_keys) VALUES (?, ?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET active = excluded.active, providers = excluded.providers, sealed_keys = excluded.sealed_keys`,
		userID, active, string(pj), s.sealer.seal(kj, userID))
	return err
}

func (s *Store) GetModelSettings(ctx context.Context, userID int64) (ModelSettings, error) {
	active, confs, keys, err := s.loadModel(ctx, userID)
	if err != nil {
		return ModelSettings{}, err
	}
	has := map[string]bool{}
	for k, v := range keys {
		has[k] = v != ""
	}
	return ModelSettings{Active: active, Providers: confs, HasKey: has}, nil
}

// Provider returns one of the user's saved models, and its key.
func (s *Store) Provider(ctx context.Context, userID int64, id string) (ProviderConf, string, error) {
	_, confs, keys, err := s.loadModel(ctx, userID)
	if err != nil {
		return ProviderConf{}, "", err
	}
	conf, ok := confs[id]
	if !ok {
		return ProviderConf{}, "", ErrNotFound
	}
	return conf, keys[id], nil
}

// ActiveProvider returns the user's default model, and its key.
func (s *Store) ActiveProvider(ctx context.Context, userID int64) (string, ProviderConf, string, error) {
	active, confs, keys, err := s.loadModel(ctx, userID)
	if err != nil {
		return "", ProviderConf{}, "", err
	}
	conf, ok := confs[active]
	if active == "" || !ok {
		return "", ProviderConf{}, "", ErrNotFound
	}
	return active, conf, keys[active], nil
}

// SaveProvider stores the saved model id, new or not, and makes it the
// default, as when there was one model of each preset.
// key == nil keeps the stored key; a pointer to "" removes it.
func (s *Store) SaveProvider(ctx context.Context, userID int64, id string, conf ProviderConf, key *string) (ModelSettings, error) {
	return s.saveProvider(ctx, userID, id, conf, key, false, true)
}

// AddProvider saves another model as id. It is the default only if there
// was none.
func (s *Store) AddProvider(ctx context.Context, userID int64, id string, conf ProviderConf, key *string) (ModelSettings, error) {
	return s.saveProvider(ctx, userID, id, conf, key, false, false)
}

// UpdateProvider changes a saved model (ErrNotFound if there is none),
// leaving the default as it was.
func (s *Store) UpdateProvider(ctx context.Context, userID int64, id string, conf ProviderConf, key *string) (ModelSettings, error) {
	return s.saveProvider(ctx, userID, id, conf, key, true, false)
}

func (s *Store) saveProvider(ctx context.Context, userID int64, id string, conf ProviderConf, key *string, mustExist, makeDefault bool) (ModelSettings, error) {
	id = strings.TrimSpace(id)
	if !modelIDRe.MatchString(id) || id == "active" {
		return ModelSettings{}, errors.New("invalid provider")
	}
	if conf.Preset == "" {
		conf.Preset = id
	}
	active, confs, keys, err := s.loadModel(ctx, userID)
	if err != nil {
		return ModelSettings{}, err
	}
	old, ok := confs[id]
	switch {
	case !ok && mustExist:
		return ModelSettings{}, ErrNotFound
	case !ok && len(confs) >= MaxModels:
		return ModelSettings{}, ErrTooManyModels
	case ok:
		conf.Added = old.Added
	default:
		conf.Added = time.Now().UTC().Format(time.RFC3339Nano)
	}
	// A saved key goes only where it was saved for: sent to another address,
	// it would reach whoever runs that one.
	if ok && key == nil && keys[id] != "" &&
		(old.Kind != conf.Kind || strings.TrimSpace(old.BaseURL) != strings.TrimSpace(conf.BaseURL)) {
		return ModelSettings{}, ErrKeyAgain
	}
	confs[id] = conf
	if key != nil {
		if k := strings.TrimSpace(*key); k == "" {
			delete(keys, id)
		} else {
			keys[id] = k
		}
	}
	if _, ok := confs[active]; makeDefault || !ok {
		active = id
	}
	if err := s.writeModel(ctx, userID, active, confs, keys); err != nil {
		return ModelSettings{}, err
	}
	ms, err := s.GetModelSettings(ctx, userID)
	ms.Saved = id
	return ms, err
}

// UseProvider makes the saved model id the default.
func (s *Store) UseProvider(ctx context.Context, userID int64, id string) (ModelSettings, error) {
	_, confs, keys, err := s.loadModel(ctx, userID)
	if err != nil {
		return ModelSettings{}, err
	}
	if _, ok := confs[id]; !ok {
		return ModelSettings{}, ErrNotFound
	}
	if err := s.writeModel(ctx, userID, id, confs, keys); err != nil {
		return ModelSettings{}, err
	}
	return s.GetModelSettings(ctx, userID)
}

// DeleteProvider removes the saved model id and its key. If it was the
// default, the first saved of those left is, or none.
func (s *Store) DeleteProvider(ctx context.Context, userID int64, id string) (ModelSettings, error) {
	active, confs, keys, err := s.loadModel(ctx, userID)
	if err != nil {
		return ModelSettings{}, err
	}
	if _, ok := confs[id]; !ok {
		return ModelSettings{}, ErrNotFound
	}
	delete(confs, id)
	delete(keys, id)
	if active == id {
		active = ""
		ids := slices.Collect(maps.Keys(confs))
		slices.SortFunc(ids, func(a, b string) int {
			return cmp.Or(cmp.Compare(confs[a].Added, confs[b].Added), cmp.Compare(a, b))
		})
		if len(ids) > 0 {
			active = ids[0]
		}
	}
	if err := s.writeModel(ctx, userID, active, confs, keys); err != nil {
		return ModelSettings{}, err
	}
	return s.GetModelSettings(ctx, userID)
}
