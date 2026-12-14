package subcmds

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The LoCoMo dataset model (add-locomo-harness design D2, D7, D8).
//
// THE LOADER IS STRICT ABOUT PARSE FAILURES AND TOLERANT OF THE CORPUS'S OWN
// DEFECTS, and the line between the two is the whole design. A silent mis-parse of
// a corpus we do not control produces a benchmark number rather than an error, so
// anything that says the loader is reading the file wrongly is fatal: a
// conversation with no sessions, a session that is not a list, a turn id whose
// session number disagrees with the session it sits in. A rule that made the
// corpus's own punctuation fatal would produce no benchmark at all, so a malformed
// evidence id is normalised where it is unambiguous and drops its question where it
// is not, and both are counted.
//
// EVERYTHING RESOLVES HERE, before a workspace exists. The failure this harness
// cannot afford is a loader that quietly produces zero evidence turns and then
// reports a plausible retrieval score for a run that measured nothing.

// locomoTurn is one dialogue turn as the corpus writes it.
//
// The image-search `query` field is DELIBERATELY NOT DECLARED. It is the string the
// shared image was found with, not what a participant saw, and it frequently names
// the answer more directly than the turn or its caption does (design D8). A field
// that cannot be decoded cannot leak into the haystack.
type locomoTurn struct {
	Speaker string `json:"speaker"`
	DiaID   string `json:"dia_id"`
	Text    string `json:"text"`
	// Caption is the corpus's description of an image the speaker shared. 37.9% of
	// gold evidence turns carry one, so it is part of the turn's text, never an
	// optional extra.
	Caption string `json:"blip_caption"`
}

// locomoQA is one QA item as the corpus writes it.
type locomoQA struct {
	Question string `json:"question"`
	// Answer is a string on most items, an integer on six, and absent on the
	// adversarial ones, so it stays raw exactly as lmeQuestion.Answer does.
	Answer json.RawMessage `json:"answer"`
	// Trap is `adversarial_answer`: the plausible WRONG answer a naive reader gives,
	// not the gold (design D5). Decoded only so a test can prove it never reaches the
	// generator or the judge; nothing on the scoring path reads it.
	Trap     json.RawMessage `json:"adversarial_answer"`
	Evidence []string        `json:"evidence"`
	Category int             `json:"category"`
}

// locomoRawConversation is one corpus item before its sessions are resolved. The
// conversation object mixes speaker names, session lists and session timestamps
// under computed keys, so it is read as raw values and walked.
type locomoRawConversation struct {
	SampleID     string                     `json:"sample_id"`
	Conversation map[string]json.RawMessage `json:"conversation"`
	QA           []locomoQA                 `json:"qa"`
}

// LoCoMo's five question categories, as the official evaluator numbers them.
const (
	locomoMultiHop    = 1
	locomoTemporal    = 2
	locomoOpenDomain  = 3
	locomoSingleHop   = 4
	locomoAdversarial = 5
)

// locomoCategoryName is the label a scoreboard prints. The number is what the
// results file records, because published figures disagree on the names and agree
// on the numbers.
func locomoCategoryName(c int) string {
	switch c {
	case locomoMultiHop:
		return "multi-hop"
	case locomoTemporal:
		return "temporal"
	case locomoOpenDomain:
		return "open-domain"
	case locomoSingleHop:
		return "single-hop"
	case locomoAdversarial:
		return "adversarial"
	}
	return fmt.Sprintf("category-%d", c)
}

// locomoCategoryByName is the inverse, for --categories. Both spellings are
// accepted so a caller can paste either a number from a paper or a name from the
// scoreboard.
func locomoCategoryByName(s string) (int, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if n, err := strconv.Atoi(s); err == nil {
		return n, n >= locomoMultiHop && n <= locomoAdversarial
	}
	for c := locomoMultiHop; c <= locomoAdversarial; c++ {
		if locomoCategoryName(c) == s {
			return c, true
		}
	}
	return 0, false
}

// locomoDateLayout parses the corpus's session timestamps ("1:56 pm on 8 May, 2023").
const locomoDateLayout = "3:04 pm on 2 January, 2006"

// locomoSession is one session, resolved.
type locomoSession struct {
	// Num is N in `session_<N>`, and the session number every turn id in it carries.
	Num int
	// DateRaw is the corpus's timestamp as written; When is its parse, valid only
	// when Dated.
	DateRaw string
	When    time.Time
	Dated   bool
	Turns   []locomoTurn
}

// ID is the key the session-granular evidence map uses, spelled as the corpus
// spells the session itself.
func (s locomoSession) ID() string { return fmt.Sprintf("session_%d", s.Num) }

// Date is the timestamp as RENDERED into turn text: the LongMemEval harness's
// layout when the corpus date parses, so the generator instructions both harnesses
// share describe what this one sends, and the corpus's own string otherwise.
func (s locomoSession) Date() string {
	if s.Dated {
		return s.When.Format(lmeDateLayout)
	}
	return s.DateRaw
}

// turnPos is a turn's coordinate inside its conversation.
type turnPos struct{ session, turn int }

// locomoConversation is one conversation with its sessions in order and every
// question resolved against it.
type locomoConversation struct {
	ID       string
	SpeakerA string
	SpeakerB string
	Sessions []locomoSession
	// pos is dia_id -> coordinate, built once at load. Derived state used for round
	// expansion and for resolving evidence, never as a second source of truth for
	// which session a turn is in: that is a parse of the id (design D2).
	pos       map[string]turnPos
	Questions []locomoQuestion
	// OrphanDates counts `session_<N>_date_time` keys with no session beside them.
	// Harmless, and counted so a change in the corpus is visible.
	OrphanDates int
}

// turns is the conversation's whole dialogue in order: session order, then turn
// order within a session.
func (c *locomoConversation) turns() []locomoTurn {
	var out []locomoTurn
	for _, s := range c.Sessions {
		out = append(out, s.Turns...)
	}
	return out
}

// locomoQuestion is one QA item resolved against its conversation.
type locomoQuestion struct {
	// ID is minted from position (`conv-26/q37`), because the corpus gives QA items
	// no id. Stable for as long as the dataset file is.
	ID       string
	ConvID   string
	Text     string
	Category int
	Answer   json.RawMessage
	trap     json.RawMessage
	// Evidence is the resolved, canonical turn ids, in the order the corpus listed
	// them, deduplicated.
	Evidence []string
	// Normalised records that at least one evidence id resolved only after
	// normalisation, with the as-written form, for the run summary.
	Normalised string
}

// isAdversarial reports whether the item asks about something the dialogue does not
// contain. Read for ANSWER SCORING only: retrieval scores it like any other item, and
// the generator never sees it (design D5).
func (q locomoQuestion) isAdversarial() bool { return q.Category == locomoAdversarial }

// locomoDrop is a question the loader could not resolve.
type locomoDrop struct {
	QuestionID string
	EvidenceID string
}

// locomoCorpus is the loaded dataset plus what the loader did to it.
type locomoCorpus struct {
	Conversations []*locomoConversation
	// Normalised counts questions with at least one evidence id that resolved only
	// after normalisation; Dropped lists the questions that did not resolve at all.
	Normalised int
	Dropped    []locomoDrop
}

// loadLoCoMo reads and resolves a LoCoMo file.
func loadLoCoMo(path string) (*locomoCorpus, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseLoCoMo(b)
}

var (
	sessionKeyRE = regexp.MustCompile(`^session_(\d+)$`)
	sessionTSRE  = regexp.MustCompile(`^session_(\d+)_date_time$`)
	diaIDRE      = regexp.MustCompile(`^D(\d+):(\d+)$`)
)

// parseDiaID reads a canonical turn id into its session and turn numbers.
func parseDiaID(id string) (session, turn int, ok bool) {
	m := diaIDRE.FindStringSubmatch(id)
	if m == nil {
		return 0, 0, false
	}
	s, err1 := strconv.Atoi(m[1])
	t, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return s, t, true
}

// parseLoCoMo resolves a LoCoMo document. Split from loadLoCoMo so tests can feed it
// fixtures without a file.
func parseLoCoMo(b []byte) (*locomoCorpus, error) {
	var raws []locomoRawConversation
	if err := json.Unmarshal(b, &raws); err != nil {
		return nil, fmt.Errorf("expected a JSON array of LoCoMo conversations: %w", err)
	}
	corpus := &locomoCorpus{}
	seen := map[string]bool{}
	for i, raw := range raws {
		if raw.SampleID == "" {
			return nil, fmt.Errorf("conversation %d has no sample_id", i)
		}
		if seen[raw.SampleID] {
			return nil, fmt.Errorf("conversation %s appears twice", raw.SampleID)
		}
		seen[raw.SampleID] = true
		conv, err := resolveConversation(raw)
		if err != nil {
			return nil, err
		}
		for qi, qa := range raw.QA {
			q, drop := resolveQuestion(conv, qi, qa)
			if drop != nil {
				corpus.Dropped = append(corpus.Dropped, *drop)
				continue
			}
			if q.Normalised != "" {
				corpus.Normalised++
			}
			conv.Questions = append(conv.Questions, q)
		}
		corpus.Conversations = append(corpus.Conversations, conv)
	}
	return corpus, nil
}

// resolveConversation builds one conversation's sessions and turn index, applying
// the fatal parse checks.
func resolveConversation(raw locomoRawConversation) (*locomoConversation, error) {
	conv := &locomoConversation{ID: raw.SampleID, pos: map[string]turnPos{}}
	dates := map[int]string{}
	var nums []int
	lists := map[int]json.RawMessage{}
	for k, v := range raw.Conversation {
		switch {
		case k == "speaker_a":
			_ = json.Unmarshal(v, &conv.SpeakerA)
		case k == "speaker_b":
			_ = json.Unmarshal(v, &conv.SpeakerB)
		case sessionKeyRE.MatchString(k):
			n, _ := strconv.Atoi(sessionKeyRE.FindStringSubmatch(k)[1])
			nums = append(nums, n)
			lists[n] = v
		case sessionTSRE.MatchString(k):
			n, _ := strconv.Atoi(sessionTSRE.FindStringSubmatch(k)[1])
			var s string
			if err := json.Unmarshal(v, &s); err == nil {
				dates[n] = s
			}
		}
	}
	if len(nums) == 0 {
		return nil, fmt.Errorf("conversation %s has no sessions; the loader is reading the file wrongly or the file is not LoCoMo", raw.SampleID)
	}
	sort.Ints(nums)
	for n := range dates {
		if _, ok := lists[n]; !ok {
			conv.OrphanDates++
		}
	}
	for _, n := range nums {
		var turns []locomoTurn
		if err := json.Unmarshal(lists[n], &turns); err != nil {
			return nil, fmt.Errorf("conversation %s: session_%d is not a list of turns: %w", raw.SampleID, n, err)
		}
		sess := locomoSession{Num: n, DateRaw: strings.TrimSpace(dates[n]), Turns: turns}
		if sess.DateRaw != "" {
			if t, err := time.Parse(locomoDateLayout, sess.DateRaw); err == nil {
				sess.When, sess.Dated = t.UTC(), true
			}
		}
		si := len(conv.Sessions)
		for ti, t := range turns {
			s, _, ok := parseDiaID(t.DiaID)
			if !ok {
				return nil, fmt.Errorf("conversation %s: session_%d turn %d has turn id %q, which is not D<session>:<turn>", raw.SampleID, n, ti, t.DiaID)
			}
			// The whole session-granular metric rests on this agreement, so it is
			// verified rather than trusted (design D2).
			if s != n {
				return nil, fmt.Errorf("conversation %s: turn %s sits in session_%d but names session %d", raw.SampleID, t.DiaID, n, s)
			}
			if _, dup := conv.pos[t.DiaID]; dup {
				return nil, fmt.Errorf("conversation %s: turn id %s appears twice", raw.SampleID, t.DiaID)
			}
			conv.pos[t.DiaID] = turnPos{session: si, turn: ti}
		}
		conv.Sessions = append(conv.Sessions, sess)
	}
	return conv, nil
}

// normaliseEvidence splits and canonicalises one evidence id as written, returning
// the ids it denotes. Narrow and deterministic on purpose (design D7): several ids
// packed into one string by a semicolon or whitespace, a stray separator after the
// D, and a zero-padded number. Anything else comes back unchanged, to fail
// resolution on its own terms.
func normaliseEvidence(written string) []string {
	fields := strings.FieldsFunc(written, func(r rune) bool {
		return r == ';' || r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		// A stray separator: "D:11:26" is "D11:26".
		if strings.HasPrefix(f, "D:") {
			f = "D" + f[2:]
		}
		// A zero pad: "D30:05" is "D30:5". Rebuilt from the parsed numbers, which
		// strips the pad on either side of the colon.
		if s, t, ok := parseDiaID(f); ok {
			f = fmt.Sprintf("D%d:%d", s, t)
		}
		out = append(out, f)
	}
	return out
}

// resolveQuestion resolves one QA item's evidence against its conversation. It
// returns the question, or the drop that removed it.
func resolveQuestion(conv *locomoConversation, qi int, qa locomoQA) (locomoQuestion, *locomoDrop) {
	q := locomoQuestion{
		ID:       fmt.Sprintf("%s/q%d", conv.ID, qi),
		ConvID:   conv.ID,
		Text:     qa.Question,
		Category: qa.Category,
		Answer:   qa.Answer,
		trap:     qa.Trap,
	}
	seen := map[string]bool{}
	var normalised []string
	for _, written := range qa.Evidence {
		if _, ok := conv.pos[written]; ok {
			if !seen[written] {
				seen[written] = true
				q.Evidence = append(q.Evidence, written)
			}
			continue
		}
		ids := normaliseEvidence(written)
		if len(ids) == 0 {
			return q, &locomoDrop{QuestionID: q.ID, EvidenceID: written}
		}
		for _, id := range ids {
			if _, ok := conv.pos[id]; !ok {
				return q, &locomoDrop{QuestionID: q.ID, EvidenceID: written}
			}
		}
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				q.Evidence = append(q.Evidence, id)
			}
		}
		normalised = append(normalised, fmt.Sprintf("%q -> %s", written, strings.Join(ids, ", ")))
	}
	q.Normalised = strings.Join(normalised, "; ")
	return q, nil
}

// locomoCaptionLabel introduces a shared image's caption inside a turn, so a reader
// can tell the caption from the speaker's own words (design D8).
const locomoCaptionLabel = "[shared an image: "

// renderLoCoMoTurn is the exact text ingest writes for one turn:
// `[<session date>] <Speaker>: <text>`, with the caption appended when the turn
// shared an image. It returns "" for a turn ingest skips, which is one with no text
// and no caption.
//
// The LongMemEval renderTurn shape with the speaker's NAME where the role was: the
// platform's turn has no speaker field, so a two-person corpus carries the speaker
// in the text or loses it (design D4).
func renderLoCoMoTurn(sessDate string, t locomoTurn) string {
	text := strings.TrimSpace(t.Text)
	caption := strings.TrimSpace(t.Caption)
	if text == "" && caption == "" {
		return ""
	}
	body := text
	if caption != "" {
		if body != "" {
			body += " "
		}
		body += locomoCaptionLabel + caption + "]"
	}
	raw := strings.TrimSpace(t.Speaker) + ": " + body
	if sessDate != "" {
		raw = "[" + sessDate + "] " + raw
	}
	return raw
}

// locomoShape is the measured shape of a selection, printed before anything is
// spent so the run's cost is visible before it is incurred and a selection that is
// not what the caller meant is caught at the start.
type locomoShape struct {
	conversations int
	sessions      int
	undated       int
	turns         int
	captioned     int
	skipped       int
	questions     int
	byCategory    map[int]int
	orphanDates   int
}

// shapeOf measures the given conversations, counting only the selected questions.
// Ingest is per conversation and whole (design D9), so sessions and turns count
// every one of a selected conversation's, whichever of its questions were chosen.
func shapeOf(convs []*locomoConversation, questions map[string][]locomoQuestion) locomoShape {
	s := locomoShape{byCategory: map[int]int{}}
	for _, c := range convs {
		s.conversations++
		s.orphanDates += c.OrphanDates
		for _, sess := range c.Sessions {
			s.sessions++
			if !sess.Dated {
				s.undated++
			}
			for _, t := range sess.Turns {
				if renderLoCoMoTurn("", t) == "" {
					s.skipped++
					continue
				}
				s.turns++
				if strings.TrimSpace(t.Caption) != "" {
					s.captioned++
				}
			}
		}
		for _, q := range questions[c.ID] {
			s.questions++
			s.byCategory[q.Category]++
		}
	}
	return s
}

// report renders the shape as the lines a run prints first.
func (s locomoShape) report() string {
	var b strings.Builder
	fmt.Fprintf(&b, "  corpus: conversations=%d sessions=%d (undated=%d) turns=%d (captioned=%d, skipped-empty=%d) questions=%d",
		s.conversations, s.sessions, s.undated, s.turns, s.captioned, s.skipped, s.questions)
	if s.orphanDates > 0 {
		fmt.Fprintf(&b, " orphan-session-dates=%d (ignored)", s.orphanDates)
	}
	b.WriteString("\n  by category:")
	cats := make([]int, 0, len(s.byCategory))
	for c := range s.byCategory {
		cats = append(cats, c)
	}
	sort.Ints(cats)
	for _, c := range cats {
		fmt.Fprintf(&b, " %d=%s:%d", c, locomoCategoryName(c), s.byCategory[c])
	}
	return b.String()
}
