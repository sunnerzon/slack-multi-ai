package main

import (
	"database/sql"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	toClaude = "claude"
	toMuse   = "muse"
)

// Job 是派给 Claude 或 Muse 的一条消息。
// Muse:   queued → sending → done（送达即完成）/ failed
// Claude: queued → sent（cc-connect 已确认收到）→ done
// 机器人空转被暂停的为 capped。
type Job struct {
	ID                                                int64
	Dst, Ch, Root, TS, UID, Who, Text, Raw, State, WA string
	Bot, At                                           bool // At: 是否直接点名
	SentAt, NextAt                                    int64
	Attempts                                          int
	Need                                              string // 仅收件箱使用：还需要判断的去向
	Last                                              string // 仅判断时使用：用户没点名时，本话题里在他之前最后说话的人
}

type Store struct{ db *sql.DB }

func now() int64 { return time.Now().UnixMilli() }

func openStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS inbox(id INTEGER PRIMARY KEY AUTOINCREMENT, ch TEXT, root TEXT, ts TEXT, uid TEXT, who TEXT, bot INT, text TEXT, raw TEXT,
  need TEXT, state TEXT, attempts INT DEFAULT 0, next_at INT DEFAULT 0, created INT, note TEXT DEFAULT '', UNIQUE(ch,ts));
CREATE INDEX IF NOT EXISTS inbox_state ON inbox(state);
CREATE TABLE IF NOT EXISTS jobs(id INTEGER PRIMARY KEY AUTOINCREMENT, dst TEXT, ch TEXT, root TEXT, ts TEXT, uid TEXT, who TEXT, bot INT, text TEXT, raw TEXT, at INT,
  state TEXT DEFAULT 'queued', wa TEXT DEFAULT '', sent_at INT DEFAULT 0, next_at INT DEFAULT 0, attempts INT DEFAULT 0, created INT, UNIQUE(ch,ts,dst));
CREATE INDEX IF NOT EXISTS jobs_state ON jobs(dst,state);
CREATE TABLE IF NOT EXISTS outbox(id INTEGER PRIMARY KEY AUTOINCREMENT, params TEXT, created INT);
CREATE TABLE IF NOT EXISTS posts(ch TEXT, root TEXT, mark TEXT, ts TEXT DEFAULT '', at INT);
CREATE INDEX IF NOT EXISTS posts_mark ON posts(ch,root,mark);
CREATE TABLE IF NOT EXISTS threads(ch TEXT, root TEXT, latest TEXT, touched INT, PRIMARY KEY(ch,root));
CREATE TABLE IF NOT EXISTS heard(ch TEXT, root TEXT, ts TEXT, who TEXT, text TEXT, PRIMARY KEY(ch,ts));
CREATE TABLE IF NOT EXISTS kv(k TEXT PRIMARY KEY, v TEXT);`)
	return &Store{db}, err
}

func (s *Store) get(k string) (v string) {
	_ = s.db.QueryRow(`SELECT v FROM kv WHERE k=?`, k).Scan(&v)
	return
}

func (s *Store) set(k, v string) error {
	_, err := s.db.Exec(`INSERT INTO kv VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}

// receive 在一个事务里登记消息并派给已点名的去向；同一条 Slack 消息只登记一次。
func (s *Store) receive(j Job, direct []string, need string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	state := "done"
	if need != "" {
		state = "judge"
	}
	r, err := tx.Exec(`INSERT OR IGNORE INTO inbox(ch,root,ts,uid,who,bot,text,raw,need,state,created) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		j.Ch, j.Root, j.TS, j.UID, j.Who, j.Bot, j.Text, j.Raw, need, state, now())
	if err != nil {
		return false, err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return false, nil
	}
	for _, d := range direct {
		if err = addJob(tx, d, j, true); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

func addJob(tx *sql.Tx, dst string, j Job, at bool) error {
	_, err := tx.Exec(`INSERT OR IGNORE INTO jobs(dst,ch,root,ts,uid,who,bot,text,raw,at,created) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		dst, j.Ch, j.Root, j.TS, j.UID, j.Who, j.Bot, j.Text, j.Raw, at, now())
	return err
}

// settle 记录判断结果和理由：派给 dsts，剩余待判断的写回 need（为空即完成）。
func (s *Store) settle(j *Job, dsts []string, need, note string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, d := range dsts {
		if err = addJob(tx, d, *j, false); err != nil {
			return err
		}
	}
	state := "done"
	if need != "" {
		state = "judge"
	}
	if _, err = tx.Exec(`UPDATE inbox SET need=?, state=?, note=trim(note||' '||?) WHERE id=?`, need, state, note, j.ID); err != nil {
		return err
	}
	return tx.Commit()
}

const inboxCols = `id,ch,root,ts,uid,who,bot,text,raw,need,attempts`

func scanInbox(r interface{ Scan(...any) error }) (*Job, error) {
	j := &Job{}
	return j, r.Scan(&j.ID, &j.Ch, &j.Root, &j.TS, &j.UID, &j.Who, &j.Bot, &j.Text, &j.Raw, &j.Need, &j.Attempts)
}

// without 从用逗号连起来的去向里去掉一个。
func without(need, dst string) string {
	return strings.Join(slices.DeleteFunc(strings.Split(need, ","), func(d string) bool { return d == dst }), ",")
}

func (s *Store) toJudge() (*Job, error) {
	j, err := scanInbox(s.db.QueryRow(`SELECT `+inboxCols+` FROM inbox WHERE state='judge' AND next_at<=? ORDER BY attempts=0 DESC, id LIMIT 1`, now()))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return j, err
}

const jobCols = `id,dst,ch,root,ts,uid,who,bot,text,raw,at,state,wa,sent_at,next_at,attempts`

func scanJob(r interface{ Scan(...any) error }) (*Job, error) {
	j := &Job{}
	err := r.Scan(&j.ID, &j.Dst, &j.Ch, &j.Root, &j.TS, &j.UID, &j.Who, &j.Bot, &j.Text, &j.Raw, &j.At, &j.State, &j.WA, &j.SentAt, &j.NextAt, &j.Attempts)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return j, err
}

func (s *Store) job(where string, args ...any) (*Job, error) {
	return scanJob(s.db.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE `+where+` LIMIT 1`, args...))
}

func (s *Store) jobs(where string, args ...any) (out []*Job, err error) {
	rows, err := s.db.Query(`SELECT `+jobCols+` FROM jobs WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) setJob(id int64, set string, args ...any) error {
	_, err := s.db.Exec(`UPDATE jobs SET `+set+` WHERE id=?`, append(args, id)...)
	return err
}

func (s *Store) count(q string, args ...any) (n int) {
	_ = s.db.QueryRow(q, args...).Scan(&n)
	return
}

func (s *Store) latest(ch, root string) (v string) {
	_ = s.db.QueryRow(`SELECT latest FROM threads WHERE ch=? AND root=?`, ch, root).Scan(&v)
	return
}

func (s *Store) setLatest(ch, root, ts string) error {
	_, err := s.db.Exec(`INSERT INTO threads VALUES(?,?,?,?) ON CONFLICT(ch,root) DO UPDATE SET latest=excluded.latest, touched=excluded.touched`, ch, root, ts, now())
	return err
}

func (s *Store) activeThreads(ch string) (out []string) {
	rows, err := s.db.Query(`SELECT root FROM threads WHERE ch=? AND touched>?`, ch, now()-7*86400_000)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var r string
		if rows.Scan(&r) == nil {
			out = append(out, r)
		}
	}
	return
}
