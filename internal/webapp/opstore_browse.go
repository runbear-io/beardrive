package webapp

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	stdpath "path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

func isPGLockTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "55p03") || strings.Contains(msg, "lock timeout")
}

func parentDir(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return sqlPathKey(p[:i+1])
	}
	return ""
}

func parentDirLogical(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i+1]
	}
	return ""
}

func baseFold(p string) string {
	return pathFold(stdpath.Base(p))
}

func opUnixNsec(t time.Time) (int64, int32) {
	if t.IsZero() {
		return 0, 0
	}
	u := t.UTC()
	return u.Unix(), int32(u.Nanosecond())
}

func timeFromUnixNsec(u int64, ns int32) time.Time {
	if u == 0 && ns == 0 {
		return time.Time{}
	}
	return time.Unix(u, int64(ns)).UTC()
}

func newerUnixNsec(au int64, an int32, bu int64, bn int32) bool {
	if au != bu {
		return au > bu
	}
	return an > bn
}

// dirAncestorsLogical returns every non-empty directory prefix containing
// logical path p, from shallowest ("a/") to deepest ("a/b/").
func dirAncestorsLogical(p string) []string {
	var out []string
	off := 0
	for {
		slash := strings.IndexByte(p[off:], '/')
		if slash < 0 {
			break
		}
		out = append(out, p[:off+slash+1])
		off += slash + 1
	}
	return out
}

func dirParentLogical(dir string) string {
	trimmed := strings.TrimSuffix(dir, "/")
	if i := strings.LastIndexByte(trimmed, '/'); i >= 0 {
		return trimmed[:i+1]
	}
	return ""
}

type projectDirAgg struct {
	dirPath     string
	parentDir   string
	directItems int64
	latestUnix  int64
	latestNsec  int32
}

func buildProjectDirRows(files map[string]FileInfo) []projectDirAgg {
	if len(files) == 0 {
		return nil
	}
	dirs := make(map[string]*projectDirAgg)
	ensure := func(d string) *projectDirAgg {
		if cur, ok := dirs[d]; ok {
			return cur
		}
		agg := &projectDirAgg{
			dirPath:   d,
			parentDir: dirParentLogical(d),
		}
		dirs[d] = agg
		return agg
	}
	for p, fi := range files {
		pd := parentDirLogical(p)
		if pd == "" {
			continue
		}
		u, ns := opUnixNsec(fi.Time)
		d := ensure(pd)
		d.directItems++
		if newerUnixNsec(u, ns, d.latestUnix, d.latestNsec) {
			d.latestUnix, d.latestNsec = u, ns
		}
	}
	// Collect all existing dir keys and walk deepest-first so every parent
	// receives +1 direct_items per direct child directory and max latest timestamp.
	all := make([]string, 0, len(dirs))
	seen := make(map[string]bool, len(dirs))
	for d := range dirs {
		for cur := d; cur != ""; cur = dirParentLogical(cur) {
			if seen[cur] {
				break
			}
			seen[cur] = true
			ensure(cur)
			all = append(all, cur)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		di, dj := strings.Count(all[i], "/"), strings.Count(all[j], "/")
		if di != dj {
			return di > dj
		}
		return all[i] > all[j]
	})
	for _, d := range all {
		cur := dirs[d]
		if cur.parentDir == "" {
			continue
		}
		par := dirs[cur.parentDir]
		par.directItems++
		if newerUnixNsec(cur.latestUnix, cur.latestNsec, par.latestUnix, par.latestNsec) {
			par.latestUnix, par.latestNsec = cur.latestUnix, cur.latestNsec
		}
	}
	out := make([]projectDirAgg, 0, len(dirs))
	for _, d := range all {
		out = append(out, *dirs[d])
	}
	return out
}

func (s *OpStore) replaceProjectDirsTx(ctx context.Context, tx *sql.Tx, project string, rows []projectDirAgg) error {
	if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM project_dirs WHERE project = ?`), project); err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	batchRows := make([][]any, 0, len(rows))
	for _, r := range rows {
		batchRows = append(batchRows, []any{
			project, sqlPathKey(r.dirPath), sqlPathKey(r.parentDir), r.directItems, r.latestUnix, r.latestNsec,
		})
	}
	return s.execBatchInsert(ctx, tx,
		`INSERT INTO project_dirs (project, dir_path, parent_dir, direct_items, latest_unix, latest_nsec) VALUES `,
		`(?,?,?,?,?,?)`,
		``, 500, batchRows,
	)
}

func (s *OpStore) updateProjectDirsForCommitTx(ctx context.Context, tx *sql.Tx, project string, prev map[string]existingPFMeta, pathList []string, touched map[string]FileInfo) error {
	if len(pathList) == 0 {
		return nil
	}
	needRecompute := false
	type dirCreateDelta struct {
		addFiles int64
		maxUnix  int64
		maxNsec  int32
	}
	deltas := make(map[string]*dirCreateDelta)
	for _, p := range pathList {
		ex, hasEx := prev[p]
		wasLive := hasEx && ex.deleted == 0
		newFI, nowLive := touched[p]
		if !wasLive && !nowLive {
			continue
		}
		if wasLive && !nowLive {
			needRecompute = true
			break
		}
		nu, nns := opUnixNsec(newFI.Time)
		if wasLive && newerUnixNsec(ex.opUnix, ex.opNsec, nu, nns) {
			needRecompute = true
			break
		}
		pd := parentDirLogical(p)
		if pd == "" {
			continue
		}
		dd := deltas[pd]
		if dd == nil {
			dd = &dirCreateDelta{}
			deltas[pd] = dd
		}
		if !wasLive {
			dd.addFiles++
		}
		if newerUnixNsec(nu, nns, dd.maxUnix, dd.maxNsec) {
			dd.maxUnix, dd.maxNsec = nu, nns
		}
	}

	if needRecompute {
		affected := make(map[string]struct{})
		for _, p := range pathList {
			for _, anc := range dirAncestorsLogical(p) {
				affected[anc] = struct{}{}
			}
		}
		return s.recomputeDirsBottomUpTx(ctx, tx, project, affected)
	}
	if len(deltas) == 0 {
		return nil
	}

	// Pure creates / forward-time updates: propagate to ancestors without COUNT(*).
	allDirs := make(map[string]struct{})
	for d := range deltas {
		for cur := d; cur != ""; cur = dirParentLogical(cur) {
			allDirs[cur] = struct{}{}
		}
	}
	dirKeys := make([]string, 0, len(allDirs))
	for d := range allDirs {
		dirKeys = append(dirKeys, d)
	}
	sort.Slice(dirKeys, func(i, j int) bool {
		di, dj := strings.Count(dirKeys[i], "/"), strings.Count(dirKeys[j], "/")
		if di != dj {
			return di > dj
		}
		return dirKeys[i] > dirKeys[j]
	})

	existingDirs := make(map[string]projectDirAgg, len(dirKeys))
	const chunk = 250
	for start := 0; start < len(dirKeys); start += chunk {
		part := dirKeys[start:min(start+chunk, len(dirKeys))]
		var b strings.Builder
		args := make([]any, 0, 1+len(part))
		args = append(args, project)
		b.WriteString(`SELECT dir_path, parent_dir, direct_items, latest_unix, latest_nsec FROM project_dirs WHERE project = ? AND dir_path IN (`)
		for i, d := range part {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			args = append(args, sqlPathKey(d))
		}
		b.WriteByte(')')
		rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var dk, pk string
			var cnt, lu int64
			var lns int32
			if err := rows.Scan(&dk, &pk, &cnt, &lu, &lns); err != nil {
				rows.Close()
				return err
			}
			d := decodeSQLPathKey(dk)
			existingDirs[d] = projectDirAgg{
				dirPath: d, parentDir: decodeSQLPathKey(pk),
				directItems: cnt, latestUnix: lu, latestNsec: lns,
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	updated := make(map[string]projectDirAgg, len(dirKeys))
	for _, d := range dirKeys {
		cur, exists := existingDirs[d]
		if !exists {
			cur = projectDirAgg{dirPath: d, parentDir: dirParentLogical(d)}
		}
		if dd := deltas[d]; dd != nil {
			cur.directItems += dd.addFiles
			if newerUnixNsec(dd.maxUnix, dd.maxNsec, cur.latestUnix, cur.latestNsec) {
				cur.latestUnix, cur.latestNsec = dd.maxUnix, dd.maxNsec
			}
		}
		updated[d] = cur
		if cur.parentDir != "" {
			parDelta := deltas[cur.parentDir]
			if parDelta == nil {
				parDelta = &dirCreateDelta{}
				deltas[cur.parentDir] = parDelta
			}
			if !exists {
				parDelta.addFiles++
			}
			if newerUnixNsec(cur.latestUnix, cur.latestNsec, parDelta.maxUnix, parDelta.maxNsec) {
				parDelta.maxUnix, parDelta.maxNsec = cur.latestUnix, cur.latestNsec
			}
		}
	}

	upsertRows := make([][]any, 0, len(updated))
	for _, d := range dirKeys {
		r := updated[d]
		upsertRows = append(upsertRows, []any{
			project, sqlPathKey(r.dirPath), sqlPathKey(r.parentDir), r.directItems, r.latestUnix, r.latestNsec,
		})
	}
	return s.execBatchInsert(ctx, tx,
		`INSERT INTO project_dirs (project, dir_path, parent_dir, direct_items, latest_unix, latest_nsec) VALUES `,
		`(?,?,?,?,?,?)`,
		` ON CONFLICT (project, dir_path) DO UPDATE SET
			direct_items=excluded.direct_items, latest_unix=excluded.latest_unix, latest_nsec=excluded.latest_nsec`,
		500, upsertRows,
	)
}

func (s *OpStore) recomputeDirsBottomUpTx(ctx context.Context, tx *sql.Tx, project string, affected map[string]struct{}) error {
	if len(affected) == 0 {
		return nil
	}
	dirs := make([]string, 0, len(affected))
	for d := range affected {
		if d != "" {
			dirs = append(dirs, d)
		}
	}
	sort.Slice(dirs, func(i, j int) bool {
		di, dj := strings.Count(dirs[i], "/"), strings.Count(dirs[j], "/")
		if di != dj {
			return di > dj
		}
		return dirs[i] > dirs[j]
	})

	for _, d := range dirs {
		dKey := sqlPathKey(d)
		var fileCnt int64
		if err := tx.QueryRowContext(ctx, s.q(`SELECT COUNT(*) FROM project_files WHERE project = ? AND deleted = 0 AND parent_dir = ?`), project, dKey).Scan(&fileCnt); err != nil {
			return err
		}
		var fileUnix sql.NullInt64
		var fileNsec sql.NullInt64
		if fileCnt > 0 {
			err := tx.QueryRowContext(ctx, s.q(`SELECT COALESCE(op_unix, 0), COALESCE(op_nsec, 0) FROM project_files WHERE project = ? AND deleted = 0 AND parent_dir = ? ORDER BY op_unix DESC NULLS LAST, op_nsec DESC NULLS LAST, path ASC LIMIT 1`), project, dKey).Scan(&fileUnix, &fileNsec)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		var subCnt int64
		if err := tx.QueryRowContext(ctx, s.q(`SELECT COUNT(*) FROM project_dirs WHERE project = ? AND parent_dir = ?`), project, dKey).Scan(&subCnt); err != nil {
			return err
		}
		var subUnix, subNsec int64
		if subCnt > 0 {
			err := tx.QueryRowContext(ctx, s.q(`SELECT latest_unix, latest_nsec FROM project_dirs WHERE project = ? AND parent_dir = ? ORDER BY latest_unix DESC, latest_nsec DESC, dir_path ASC LIMIT 1`), project, dKey).Scan(&subUnix, &subNsec)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		total := fileCnt + subCnt
		if total == 0 {
			if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM project_dirs WHERE project = ? AND dir_path = ?`), project, dKey); err != nil {
				return err
			}
			continue
		}
		fu, fns := fileUnix.Int64, int32(fileNsec.Int64)
		su, sns := subUnix, int32(subNsec)
		lu, lns := fu, fns
		if newerUnixNsec(su, sns, lu, lns) {
			lu, lns = su, sns
		}
		if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO project_dirs (project, dir_path, parent_dir, direct_items, latest_unix, latest_nsec)
			VALUES (?,?,?,?,?,?)
			ON CONFLICT (project, dir_path) DO UPDATE SET
				parent_dir=excluded.parent_dir, direct_items=excluded.direct_items, latest_unix=excluded.latest_unix, latest_nsec=excluded.latest_nsec`),
			project, dKey, sqlPathKey(dirParentLogical(d)), total, lu, lns,
		); err != nil {
			return err
		}
	}
	return nil
}

// backfillMissingDirFields fills parent_dir, base_fold, op_unix, op_nsec (and
// empty path_fold) in batches of 1000 per transaction for rows written prior to
// Deploy A or by older pods during a mixed rollout.
func (s *OpStore) backfillMissingDirFields(ctx context.Context, project string) error {
	const batchLimit = 1000
	for {
		var rows *sql.Rows
		var err error
		if project != "" {
			rows, err = s.r.QueryContext(ctx,
				s.q(`SELECT project, path, op_time, path_fold FROM project_files WHERE project = ? AND deleted = 0 AND (parent_dir IS NULL OR base_fold IS NULL OR op_unix IS NULL OR op_nsec IS NULL) LIMIT ?`),
				project, batchLimit,
			)
		} else {
			rows, err = s.r.QueryContext(ctx,
				s.q(`SELECT project, path, op_time, path_fold FROM project_files WHERE deleted = 0 AND (parent_dir IS NULL OR base_fold IS NULL OR op_unix IS NULL OR op_nsec IS NULL) LIMIT ?`),
				batchLimit,
			)
		}
		if err != nil {
			return err
		}
		type item struct {
			proj, rawPath, opTime, pf string
		}
		var batch []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.proj, &it.rawPath, &it.opTime, &it.pf); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, it)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(batch) == 0 {
			return nil
		}
		if s.testBackfillHook != nil {
			s.testBackfillHook()
		}

		tx, err := s.w.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if err := s.applyDirFieldsBatchTx(ctx, tx, func() []dirFieldUpd {
			upds := make([]dirFieldUpd, len(batch))
			for i, it := range batch {
				logical := decodeSQLPathKey(it.rawPath)
				var ts time.Time
				if it.opTime != "" {
					ts, _ = time.Parse(time.RFC3339Nano, it.opTime)
				}
				u, ns := opUnixNsec(ts)
				pf := it.pf
				if pf == "" {
					pf = pathFold(logical)
				}
				upds[i] = dirFieldUpd{
					project:    it.proj,
					rawPath:    it.rawPath,
					origOpTime: it.opTime,
					parentDir:  parentDir(logical),
					baseFold:   baseFold(logical),
					pathFold:   pf,
					opUnix:     u,
					opNsec:     ns,
				}
			}
			return upds
		}()); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if len(batch) < batchLimit {
			return nil
		}
	}
}

type dirFieldUpd struct {
	project    string
	rawPath    string
	origOpTime string
	parentDir  string
	baseFold   string
	pathFold   string
	opUnix     int64
	opNsec     int32
}

func (s *OpStore) applyDirFieldsBatchTx(ctx context.Context, tx *sql.Tx, upds []dirFieldUpd) error {
	if len(upds) == 0 {
		return nil
	}
	const chunkSize = 250
	for start := 0; start < len(upds); start += chunkSize {
		chunk := upds[start:min(start+chunkSize, len(upds))]
		if s.d == dialectPostgres {
			var b strings.Builder
			b.WriteString(`UPDATE project_files AS pf SET parent_dir = v.pd, base_fold = v.bf, path_fold = v.pf, op_unix = v.ou, op_nsec = v.ons FROM (VALUES `)
			args := make([]any, 0, len(chunk)*8)
			for i, u := range chunk {
				if i > 0 {
					b.WriteByte(',')
				}
				off := i*8 + 1
				fmt.Fprintf(&b, `($%d::text,$%d::text,$%d::text,$%d::text,$%d::text,$%d::text,$%d::bigint,$%d::integer)`,
					off, off+1, off+2, off+3, off+4, off+5, off+6, off+7)
				args = append(args, u.project, u.rawPath, u.origOpTime, u.parentDir, u.baseFold, u.pathFold, u.opUnix, int(u.opNsec))
			}
			// Guard on deleted = 0 AND op_time = v.ot so a stale read before tx
			// never overwrites a concurrent CommitOps update with older op_unix/op_nsec.
			b.WriteString(`) AS v(proj, p, ot, pd, bf, pf, ou, ons) WHERE pf.project = v.proj AND pf.path = v.p AND pf.deleted = 0 AND pf.op_time = v.ot`)
			if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
				return err
			}
			continue
		}
		stmt, err := tx.PrepareContext(ctx, `UPDATE project_files SET parent_dir = ?, base_fold = ?, path_fold = ?, op_unix = ?, op_nsec = ? WHERE project = ? AND path = ? AND deleted = 0 AND op_time = ?`)
		if err != nil {
			return err
		}
		for _, u := range chunk {
			if _, err := stmt.ExecContext(ctx, u.parentDir, u.baseFold, u.pathFold, u.opUnix, int(u.opNsec), u.project, u.rawPath, u.origOpTime); err != nil {
				_ = stmt.Close()
				return err
			}
		}
		if err := stmt.Close(); err != nil {
			return err
		}
	}
	return nil
}

// refreshTouchedDirFieldsTx ensures project_files rows for paths touched during
// an old Deploy-A pod commit have accurate parent_dir, base_fold, op_unix, op_nsec.
func (s *OpStore) refreshTouchedDirFieldsTx(ctx context.Context, tx *sql.Tx, project string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	var upds []dirFieldUpd
	const chunk = 250
	for start := 0; start < len(paths); start += chunk {
		part := paths[start:min(start+chunk, len(paths))]
		var b strings.Builder
		args := make([]any, 0, 1+len(part))
		args = append(args, project)
		b.WriteString(`SELECT path, op_time, path_fold, parent_dir, base_fold, op_unix, op_nsec FROM project_files WHERE project = ? AND deleted = 0 AND path IN (`)
		for i, p := range part {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			args = append(args, sqlPathKey(p))
		}
		b.WriteByte(')')
		rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var rawPath, opTime, pf string
			var pd, bf sql.NullString
			var ou, ons sql.NullInt64
			if err := rows.Scan(&rawPath, &opTime, &pf, &pd, &bf, &ou, &ons); err != nil {
				rows.Close()
				return err
			}
			logical := decodeSQLPathKey(rawPath)
			var ts time.Time
			if opTime != "" {
				ts, _ = time.Parse(time.RFC3339Nano, opTime)
			}
			wantU, wantNs := opUnixNsec(ts)
			wantPD := parentDir(logical)
			wantBF := baseFold(logical)
			wantPF := pf
			if wantPF == "" {
				wantPF = pathFold(logical)
			}
			if !pd.Valid || !bf.Valid || !ou.Valid || !ons.Valid ||
				pd.String != wantPD || bf.String != wantBF || ou.Int64 != wantU || int32(ons.Int64) != wantNs || pf == "" {
				upds = append(upds, dirFieldUpd{
					project:    project,
					rawPath:    rawPath,
					origOpTime: opTime,
					parentDir:  wantPD,
					baseFold:   wantBF,
					pathFold:   wantPF,
					opUnix:     wantU,
					opNsec:     wantNs,
				})
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	return s.applyDirFieldsBatchTx(ctx, tx, upds)
}

func (s *OpStore) ensureDirsReady(ctx context.Context, project string) error {
	if err := s.backfillMissingDirFields(ctx, project); err != nil {
		return err
	}
	var liveSeq, dirsSeq int64
	err := s.r.QueryRowContext(ctx, s.q(`SELECT seq, dirs_seq FROM project_seq WHERE project = ?`), project).Scan(&liveSeq, &dirsSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if dirsSeq == liveSeq && dirsSeq >= 0 {
		return nil
	}
	ch := s.dirsFlight.DoChan(project, func() (any, error) {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cancel()
		return nil, s.rebuildOrCatchUpDirs(dctx, project)
	})
	select {
	case res := <-ch:
		return res.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *OpStore) queryTouchedPathsRange(ctx context.Context, q opQuerier, project string, afterSeq, maxSeq int64, limit int) ([]string, bool, error) {
	rows, err := q.QueryContext(ctx, s.q(`SELECT DISTINCT path, path_raw FROM journal_ops WHERE project = ? AND server_seq > ? AND server_seq <= ? LIMIT ?`),
		project, afterSeq, maxSeq, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p, raw string
		if err := rows.Scan(&p, &raw); err != nil {
			return nil, false, err
		}
		out = append(out, decodeOpPath(p, raw))
		if len(out) > limit {
			return nil, true, nil
		}
	}
	return out, false, rows.Err()
}

func (s *OpStore) loadAllDirAggFromLiveFiles(ctx context.Context, q opQuerier, project string) ([]projectDirAgg, []dirFieldUpd, error) {
	rows, err := q.QueryContext(ctx, s.q(`SELECT path, op_time, path_fold, parent_dir, base_fold, op_unix, op_nsec FROM project_files WHERE project = ? AND deleted = 0`), project)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	files := make(map[string]FileInfo)
	var upds []dirFieldUpd
	for rows.Next() {
		var rawPath, opTime, pf string
		var pd, bf sql.NullString
		var ou, ons sql.NullInt64
		if err := rows.Scan(&rawPath, &opTime, &pf, &pd, &bf, &ou, &ons); err != nil {
			return nil, nil, err
		}
		p := decodeSQLPathKey(rawPath)
		var ts time.Time
		if opTime != "" {
			if parsed, perr := time.Parse(time.RFC3339Nano, opTime); perr == nil {
				ts = parsed
			}
		}
		if ts.IsZero() && ou.Valid && ons.Valid {
			ts = timeFromUnixNsec(ou.Int64, int32(ons.Int64))
		}
		wantPD := parentDir(p)
		wantBF := baseFold(p)
		wantPF := pf
		if wantPF == "" {
			wantPF = pathFold(p)
		}
		wantU, wantNs := opUnixNsec(ts)
		if !pd.Valid || !bf.Valid || !ou.Valid || !ons.Valid ||
			pd.String != wantPD || bf.String != wantBF || ou.Int64 != wantU || int32(ons.Int64) != wantNs || pf == "" {
			upds = append(upds, dirFieldUpd{
				project:    project,
				rawPath:    rawPath,
				origOpTime: opTime,
				parentDir:  wantPD,
				baseFold:   wantBF,
				pathFold:   wantPF,
				opUnix:     wantU,
				opNsec:     wantNs,
			})
		}
		files[p] = FileInfo{Time: ts}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return buildProjectDirRows(files), upds, nil
}

func (s *OpStore) rebuildOrCatchUpDirs(ctx context.Context, project string) error {
	// Aggregate outside project_seq FOR UPDATE so writers (CommitOps) are never
	// blocked while scanning a large project.
	const maxIncrementalPaths = 5000

	rtx, err := s.beginReadSnapshotTx(ctx)
	if err != nil {
		return err
	}
	var snapLiveSeq, snapDirsSeq int64
	err = rtx.QueryRowContext(ctx, s.q(`SELECT seq, dirs_seq FROM project_seq WHERE project = ?`), project).Scan(&snapLiveSeq, &snapDirsSeq)
	if errors.Is(err, sql.ErrNoRows) {
		_ = rtx.Rollback()
		return nil
	}
	if err != nil {
		_ = rtx.Rollback()
		return err
	}
	if snapDirsSeq == snapLiveSeq && snapDirsSeq >= 0 {
		_ = rtx.Rollback()
		return nil
	}
	fullRebuild := snapDirsSeq < 0 || snapDirsSeq > snapLiveSeq
	var snapTouched []string
	if !fullRebuild && snapLiveSeq > snapDirsSeq {
		var tooMany bool
		snapTouched, tooMany, err = s.queryTouchedPathsRange(ctx, rtx, project, snapDirsSeq, snapLiveSeq, maxIncrementalPaths)
		if err != nil {
			_ = rtx.Rollback()
			return err
		}
		if tooMany {
			fullRebuild = true
		}
	}
	var snapAllDirs []projectDirAgg
	var snapStaleUpds []dirFieldUpd
	if fullRebuild {
		snapAllDirs, snapStaleUpds, err = s.loadAllDirAggFromLiveFiles(ctx, rtx, project)
		if err != nil {
			_ = rtx.Rollback()
			return err
		}
	}
	_ = rtx.Rollback()

	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	liveSeq, _, _, _, _, liveDirsSeq, err := s.lockProjectSeqWithDirsTx(ctx, tx, project)
	if err != nil {
		return err
	}
	if liveDirsSeq == liveSeq && liveDirsSeq >= 0 {
		return tx.Commit()
	}

	if liveDirsSeq != snapDirsSeq || liveSeq < snapLiveSeq {
		// Another instance altered the watermark concurrently: recompute under lock.
		full := liveDirsSeq < 0 || liveDirsSeq > liveSeq
		var touched []string
		if !full && liveSeq > liveDirsSeq {
			var tooMany bool
			touched, tooMany, err = s.queryTouchedPathsRange(ctx, tx, project, liveDirsSeq, liveSeq, maxIncrementalPaths)
			if err != nil {
				return err
			}
			if tooMany {
				full = true
			}
		}
		if full {
			allDirs, staleUpds, err := s.loadAllDirAggFromLiveFiles(ctx, tx, project)
			if err != nil {
				return err
			}
			if err := s.applyDirFieldsBatchTx(ctx, tx, staleUpds); err != nil {
				return err
			}
			if err := s.replaceProjectDirsTx(ctx, tx, project, allDirs); err != nil {
				return err
			}
		} else if len(touched) > 0 {
			if err := s.refreshTouchedDirFieldsTx(ctx, tx, project, touched); err != nil {
				return err
			}
			affected := make(map[string]struct{})
			for _, p := range touched {
				for _, anc := range dirAncestorsLogical(p) {
					affected[anc] = struct{}{}
				}
			}
			if err := s.recomputeDirsBottomUpTx(ctx, tx, project, affected); err != nil {
				return err
			}
		}
	} else if fullRebuild {
		if err := s.applyDirFieldsBatchTx(ctx, tx, snapStaleUpds); err != nil {
			return err
		}
		if err := s.replaceProjectDirsTx(ctx, tx, project, snapAllDirs); err != nil {
			return err
		}
		if liveSeq > snapLiveSeq {
			tail, tooMany, err := s.queryTouchedPathsRange(ctx, tx, project, snapLiveSeq, liveSeq, maxIncrementalPaths)
			if err != nil {
				return err
			}
			if tooMany {
				allDirs, staleUpds, err := s.loadAllDirAggFromLiveFiles(ctx, tx, project)
				if err != nil {
					return err
				}
				if err := s.applyDirFieldsBatchTx(ctx, tx, staleUpds); err != nil {
					return err
				}
				if err := s.replaceProjectDirsTx(ctx, tx, project, allDirs); err != nil {
					return err
				}
			} else if len(tail) > 0 {
				if err := s.refreshTouchedDirFieldsTx(ctx, tx, project, tail); err != nil {
					return err
				}
				affected := make(map[string]struct{})
				for _, p := range tail {
					for _, anc := range dirAncestorsLogical(p) {
						affected[anc] = struct{}{}
					}
				}
				if err := s.recomputeDirsBottomUpTx(ctx, tx, project, affected); err != nil {
					return err
				}
			}
		}
	} else {
		allTouched := append([]string(nil), snapTouched...)
		if liveSeq > snapLiveSeq {
			tail, tooMany, err := s.queryTouchedPathsRange(ctx, tx, project, snapLiveSeq, liveSeq, maxIncrementalPaths)
			if err != nil {
				return err
			}
			if tooMany {
				allDirs, staleUpds, err := s.loadAllDirAggFromLiveFiles(ctx, tx, project)
				if err != nil {
					return err
				}
				if err := s.applyDirFieldsBatchTx(ctx, tx, staleUpds); err != nil {
					return err
				}
				if err := s.replaceProjectDirsTx(ctx, tx, project, allDirs); err != nil {
					return err
				}
				allTouched = nil
			} else {
				allTouched = append(allTouched, tail...)
			}
		}
		if len(allTouched) > 0 {
			if err := s.refreshTouchedDirFieldsTx(ctx, tx, project, allTouched); err != nil {
				return err
			}
			affected := make(map[string]struct{})
			for _, p := range allTouched {
				for _, anc := range dirAncestorsLogical(p) {
					affected[anc] = struct{}{}
				}
			}
			if err := s.recomputeDirsBottomUpTx(ctx, tx, project, affected); err != nil {
				return err
			}
		}
	}

	if _, err := tx.ExecContext(ctx, s.q(`UPDATE project_seq SET dirs_seq = ? WHERE project = ?`), liveSeq, project); err != nil {
		return err
	}
	return tx.Commit()
}

// ---- Dedicated Move Resolution (OpStore.ResolveForward + OpStore.ResolveFolder) ----

// ResolveForward resolves where a missing path moved to by following the LAST
// delete event at each hop until it lands on a live file in project_files.
// Mirrors moves.go:resolveForward (lines 195-213) 100%.
func (s *OpStore) ResolveForward(ctx context.Context, project, p string) (string, bool, error) {
	tx, err := s.beginReadSnapshotTx(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	res, err := s.resolveForwardBatchTx(ctx, tx, project, []string{p})
	if err != nil {
		return "", false, err
	}
	to, ok := res[p]
	return to, ok, nil
}

// ResolveFolder derives a folder redirect when no live file exists under dir/
// and every deleted file under dir/ moved cleanly to newdir/<same suffix>.
// Mirrors moves.go:resolveFolder (lines 336-367) 100%.
func (s *OpStore) ResolveFolder(ctx context.Context, project, dir string) (string, bool, error) {
	dir = strings.Trim(dir, "/")
	if dir == "" {
		return "", false, nil
	}
	prefix := dir + "/"

	tx, err := s.beginReadSnapshotTx(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()

	hasLive, err := s.hasLivePrefixTx(ctx, tx, project, prefix)
	if err != nil {
		return "", false, err
	}
	if hasLive {
		return "", false, nil
	}

	// Collect every deleted path under prefix from project_move_halves.
	var srcs []string
	var b strings.Builder
	args := []any{project, sqlPathKey(prefix), sqlPathKey(prefixUpper(prefix))}
	b.WriteString(`SELECT DISTINCT path FROM project_move_halves WHERE project = ? AND half_kind = 'D' AND path >= ? AND path < ?`)
	rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
	if err != nil {
		return "", false, err
	}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return "", false, err
		}
		p := decodeSQLPathKey(raw)
		if strings.HasPrefix(p, prefix) {
			srcs = append(srcs, p)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", false, err
	}
	rows.Close()

	// Also check rawPathSQLPrefix delete halves in case dir or any child is non-UTF-8.
	rawRows, err := tx.QueryContext(ctx,
		s.q(`SELECT DISTINCT path FROM project_move_halves WHERE project = ? AND half_kind = 'D' AND path >= ? AND path < ?`),
		project, rawPathSQLPrefix, rawPathSQLUpper,
	)
	if err != nil {
		return "", false, err
	}
	for rawRows.Next() {
		var raw string
		if err := rawRows.Scan(&raw); err != nil {
			rawRows.Close()
			return "", false, err
		}
		p := decodeSQLPathKey(raw)
		if strings.HasPrefix(p, prefix) {
			srcs = append(srcs, p)
		}
	}
	if err := rawRows.Err(); err != nil {
		rawRows.Close()
		return "", false, err
	}
	rawRows.Close()

	if len(srcs) == 0 {
		return "", false, nil
	}

	resolved, err := s.resolveForwardBatchTx(ctx, tx, project, srcs)
	if err != nil {
		return "", false, err
	}
	dest := ""
	for _, src := range srcs {
		to, ok := resolved[src]
		if !ok {
			return "", false, nil
		}
		suffix := strings.TrimPrefix(src, prefix)
		if !strings.HasSuffix(to, "/"+suffix) {
			return "", false, nil
		}
		nd := strings.TrimSuffix(to, "/"+suffix)
		if nd == "" || (dest != "" && nd != dest) {
			return "", false, nil
		}
		dest = nd
	}
	return dest, dest != "", nil
}

func (s *OpStore) hasLivePrefixTx(ctx context.Context, tx *sql.Tx, project, prefix string) (bool, error) {
	var b strings.Builder
	args := []any{project}
	b.WriteString(`SELECT 1 FROM project_files WHERE project = ? AND deleted = 0`)
	if prefix != "" {
		b.WriteString(` AND path >= ? AND path < ?`)
		args = append(args, sqlPathKey(prefix), sqlPathKey(prefixUpper(prefix)))
	}
	appendExcludeRawPathSQL(&b, &args)
	b.WriteString(` LIMIT 1`)
	var one int
	err := tx.QueryRowContext(ctx, s.q(b.String()), args...).Scan(&one)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	rawRows, err := tx.QueryContext(ctx,
		s.q(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND path >= ? AND path < ?`),
		project, rawPathSQLPrefix, rawPathSQLUpper,
	)
	if err != nil {
		return false, err
	}
	defer rawRows.Close()
	for rawRows.Next() {
		var raw string
		if err := rawRows.Scan(&raw); err != nil {
			return false, err
		}
		if prefix == "" || strings.HasPrefix(decodeSQLPathKey(raw), prefix) {
			return true, nil
		}
	}
	return false, rawRows.Err()
}

func (s *OpStore) resolveForwardBatchTx(ctx context.Context, tx *sql.Tx, project string, paths []string) (map[string]string, error) {
	type fwdState struct {
		orig string
		cur  string
		seen map[string]bool
		done bool
		to   string
	}
	type moveKey struct {
		dev  string
		blob string
	}
	states := make([]fwdState, len(paths))
	for i, p := range paths {
		states[i] = fwdState{
			orig: p,
			cur:  p,
			seen: map[string]bool{p: true},
		}
	}

	const chunkLimit = 500
	for hop := 0; hop < maxChain; hop++ {
		pathSet := map[string]struct{}{}
		for i := range states {
			if !states[i].done {
				pathSet[states[i].cur] = struct{}{}
			}
		}
		if len(pathSet) == 0 {
			break
		}
		curPaths := make([]string, 0, len(pathSet))
		for p := range pathSet {
			curPaths = append(curPaths, p)
		}
		sort.Strings(curPaths)

		deletesByPath := make(map[string][]moveHalf, len(curPaths))
		for start := 0; start < len(curPaths); start += chunkLimit {
			batch := curPaths[start:min(start+chunkLimit, len(curPaths))]
			var b strings.Builder
			args := make([]any, 0, 1+len(batch))
			args = append(args, project)
			b.WriteString(`SELECT path, blob, dev, op_time FROM project_move_halves WHERE project = ? AND half_kind = 'D' AND path IN (`)
			for i, p := range batch {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('?')
				args = append(args, sqlPathKey(p))
			}
			b.WriteByte(')')
			rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var pKey, blob, dev, opTime string
				if err := rows.Scan(&pKey, &blob, &dev, &opTime); err != nil {
					rows.Close()
					return nil, err
				}
				p := decodeSQLPathKey(pKey)
				ts, _ := time.Parse(time.RFC3339Nano, opTime)
				deletesByPath[p] = append(deletesByPath[p], moveHalf{
					path: p, blob: blob, dev: dev, at: ts,
				})
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, err
			}
			rows.Close()
		}
		for p, ds := range deletesByPath {
			sort.Slice(ds, func(i, j int) bool {
				if !ds[i].at.Equal(ds[j].at) {
					return ds[i].at.Before(ds[j].at)
				}
				if ds[i].dev != ds[j].dev {
					return ds[i].dev < ds[j].dev
				}
				return ds[i].blob < ds[j].blob
			})
			deletesByPath[p] = ds
		}

		lastDel := make([]*moveHalf, len(states))
		needBlobsMap := map[string]struct{}{}
		needKeys := map[moveKey]bool{}
		for i := range states {
			st := &states[i]
			if st.done {
				continue
			}
			ds := deletesByPath[st.cur]
			if len(ds) == 0 {
				st.done = true
				continue
			}
			d := ds[len(ds)-1]
			lastDel[i] = &d
			needBlobsMap[d.blob] = struct{}{}
			needKeys[moveKey{dev: d.dev, blob: d.blob}] = true
		}
		if len(needBlobsMap) == 0 {
			break
		}

		needBlobs := make([]string, 0, len(needBlobsMap))
		for bl := range needBlobsMap {
			needBlobs = append(needBlobs, bl)
		}
		sort.Strings(needBlobs)

		type bucket struct {
			creates []moveHalf
			deletes []moveHalf
		}
		buckets := map[moveKey]*bucket{}
		for start := 0; start < len(needBlobs); start += chunkLimit {
			batch := needBlobs[start:min(start+chunkLimit, len(needBlobs))]
			var b strings.Builder
			args := make([]any, 0, 1+len(batch))
			args = append(args, project)
			b.WriteString(`SELECT half_kind, path, blob, dev, op_time FROM project_move_halves WHERE project = ? AND blob IN (`)
			for i, bl := range batch {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('?')
				args = append(args, bl)
			}
			b.WriteByte(')')
			rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var hk, pKey, blob, dev, opTime string
				if err := rows.Scan(&hk, &pKey, &blob, &dev, &opTime); err != nil {
					rows.Close()
					return nil, err
				}
				k := moveKey{dev: dev, blob: blob}
				if !needKeys[k] {
					continue
				}
				bk := buckets[k]
				if bk == nil {
					bk = &bucket{}
					buckets[k] = bk
				}
				ts, _ := time.Parse(time.RFC3339Nano, opTime)
				mh := moveHalf{path: decodeSQLPathKey(pKey), blob: blob, dev: dev, at: ts}
				if hk == "C" {
					bk.creates = append(bk.creates, mh)
				} else {
					bk.deletes = append(bk.deletes, mh)
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, err
			}
			rows.Close()
		}

		paired := make(map[moveKey]moveIndex, len(buckets))
		for k, bk := range buckets {
			if len(bk.creates) > 0 && len(bk.deletes) > 0 {
				paired[k] = pairMoves(bk.creates, bk.deletes)
			}
		}

		candSet := map[string]struct{}{}
		candTargets := make([]string, len(states))
		for i := range states {
			d := lastDel[i]
			if d == nil {
				continue
			}
			st := &states[i]
			k := moveKey{dev: d.dev, blob: d.blob}
			to := ""
			if mi, ok := paired[k]; ok {
				evs := mi[st.cur]
				if len(evs) > 0 {
					// Match the LAST delete event (same semantics as moves.go:202).
					to = evs[len(evs)-1].To
				}
			}
			if to == "" || st.seen[to] {
				st.done = true
				continue
			}
			st.seen[to] = true
			candTargets[i] = to
			candSet[to] = struct{}{}
		}
		if len(candSet) == 0 {
			break
		}

		candList := make([]string, 0, len(candSet))
		for c := range candSet {
			candList = append(candList, c)
		}
		sort.Strings(candList)
		liveSet := make(map[string]bool, len(candList))
		for start := 0; start < len(candList); start += chunkLimit {
			batch := candList[start:min(start+chunkLimit, len(candList))]
			var b strings.Builder
			args := make([]any, 0, 1+len(batch))
			args = append(args, project)
			b.WriteString(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND path IN (`)
			for i, p := range batch {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('?')
				args = append(args, sqlPathKey(p))
			}
			b.WriteByte(')')
			rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var pKey string
				if err := rows.Scan(&pKey); err != nil {
					rows.Close()
					return nil, err
				}
				liveSet[decodeSQLPathKey(pKey)] = true
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, err
			}
			rows.Close()
		}

		for i := range states {
			to := candTargets[i]
			if to == "" {
				continue
			}
			if liveSet[to] {
				states[i].to = to
				states[i].done = true
			} else {
				states[i].cur = to
			}
		}
	}

	out := make(map[string]string)
	for i := range states {
		if states[i].to != "" {
			out[states[i].orig] = states[i].to
		}
	}
	return out, nil
}

// ---- Wire Types for /dir, /resolve?stat=1, /search, /summary, /insights ----

type DirListDir struct {
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	ItemCount int64     `json:"item_count"`
	Time      time.Time `json:"time,omitzero"`
}

type DirListFile struct {
	Name          string    `json:"name"`
	Path          string    `json:"path"`
	Size          int64     `json:"size,omitempty"`
	Time          time.Time `json:"time,omitzero"`
	User          string    `json:"user,omitempty"`
	UserName      string    `json:"user_name,omitempty"`
	Author        string    `json:"author,omitempty"`
	Device        string    `json:"device,omitempty"`
	Link          string    `json:"link,omitempty"`
	ConflictCount int       `json:"conflict_count,omitempty"`
}

type DirPage struct {
	Prefix     string        `json:"prefix"`
	DirCount   int           `json:"dir_count"`
	FileCount  int           `json:"file_count"`
	HasSystem  bool          `json:"has_system"`
	Dirs       []DirListDir  `json:"dirs"`
	Files      []DirListFile `json:"files"`
	HasMore    bool          `json:"has_more"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

type dirCursor struct {
	Phase string `json:"k"` // "d" or "f"
	Path  string `json:"p"` // SQL key / logical path
	Unix  int64  `json:"u,omitempty"`
	Nsec  int32  `json:"n,omitempty"`
}

func encodeDirCursor(c dirCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeDirCursor(raw string) (dirCursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return dirCursor{}, err
	}
	var c dirCursor
	if err := json.Unmarshal(b, &c); err != nil {
		return dirCursor{}, err
	}
	if c.Phase != "d" && c.Phase != "f" {
		return dirCursor{}, errors.New("invalid cursor phase")
	}
	return c, nil
}

// ListDirPage serves GET /dir on S2.
func (s *OpStore) ListDirPage(ctx context.Context, project, prefix string, limit int, cursorRaw, sortOrder string, includeSystem bool, vis pathFilter) (DirPage, error) {
	if err := s.ensureDirsReady(ctx, project); err != nil {
		return DirPage{}, err
	}
	var cur dirCursor
	hasCur := false
	if cursorRaw != "" {
		var err error
		cur, err = decodeDirCursor(cursorRaw)
		if err != nil {
			return DirPage{}, err
		}
		hasCur = true
	}

	// If vis hides paths or prefix is non-UTF-8, compute strictly from visible live files.
	if vis.hides() || !utf8.ValidString(prefix) {
		files, err := s.loadVisibleFilesUnderPrefix(ctx, project, prefix, vis)
		if err != nil {
			return DirPage{}, err
		}
		return buildDirPageFromFiles(prefix, files, limit, cur, hasCur, sortOrder, includeSystem), nil
	}

	parentKey := sqlPathKey(prefix)

	// 1. Counts & has_system via index-only scans on project_dirs + project_files.
	var totalDirs, sysDirs, totalFiles, sysFiles int
	if err := s.r.QueryRowContext(ctx, s.q(`SELECT COUNT(*) FROM project_dirs WHERE project = ? AND parent_dir = ?`), project, parentKey).Scan(&totalDirs); err != nil {
		return DirPage{}, err
	}
	if totalDirs > 0 {
		if err := s.r.QueryRowContext(ctx, s.q(`SELECT COUNT(*) FROM project_dirs WHERE project = ? AND parent_dir = ? AND ((dir_path >= ? AND dir_path < ?) OR dir_path = ?)`),
			project, parentKey, prefix+".", prefix+"/", prefix+"_lint.py/",
		).Scan(&sysDirs); err != nil {
			return DirPage{}, err
		}
	}
	if err := s.r.QueryRowContext(ctx, s.q(`SELECT COUNT(*) FROM project_files WHERE project = ? AND deleted = 0 AND parent_dir = ?`), project, parentKey).Scan(&totalFiles); err != nil {
		return DirPage{}, err
	}
	var foldedCopies map[string]bool
	var conflictCounts map[string]int
	var foldedPlain, foldedSys int
	if totalFiles > 0 {
		if err := s.r.QueryRowContext(ctx, s.q(`SELECT COUNT(*) FROM project_files WHERE project = ? AND deleted = 0 AND parent_dir = ? AND ((path >= ? AND path < ?) OR path = ?)`),
			project, parentKey, prefix+".", prefix+"/", prefix+"_lint.py",
		).Scan(&sysFiles); err != nil {
			return DirPage{}, err
		}
		// Direct conflict copies in prefix (scoped strictly to parent_dir).
		var cerr error
		foldedCopies, conflictCounts, foldedPlain, foldedSys, cerr = s.dirConflictSummary(ctx, project, prefix, parentKey)
		if cerr != nil {
			return DirPage{}, cerr
		}
	}

	hasSystem := (sysDirs + (sysFiles - foldedSys)) > 0
	dirCount := totalDirs - sysDirs
	fileCount := (totalFiles - sysFiles) - foldedPlain
	if includeSystem {
		dirCount = totalDirs
		fileCount = totalFiles - (foldedPlain + foldedSys)
	}
	if dirCount < 0 {
		dirCount = 0
	}
	if fileCount < 0 {
		fileCount = 0
	}

	out := DirPage{
		Prefix:    prefix,
		DirCount:  dirCount,
		FileCount: fileCount,
		HasSystem: hasSystem,
		Dirs:      []DirListDir{},
		Files:     []DirListFile{},
	}

	rem := limit
	hasMore := false
	var lastCur dirCursor

	if sortOrder == "recent" {
		var dirs []DirListDir
		var moreDirs bool
		if dirCount > 0 {
			var err error
			dirs, moreDirs, err = s.queryDirsPage(ctx, project, prefix, parentKey, limit, cur, hasCur, sortOrder, includeSystem)
			if err != nil {
				return DirPage{}, err
			}
		}
		var files []DirListFile
		var moreFiles bool
		if fileCount > 0 {
			var err error
			files, moreFiles, err = s.queryFilesPage(ctx, project, prefix, parentKey, limit, cur, hasCur, sortOrder, includeSystem, foldedCopies, conflictCounts)
			if err != nil {
				return DirPage{}, err
			}
		}
		out.Dirs, out.Files, lastCur, hasMore = mergeRecentDirAndFiles(dirs, moreDirs, files, moreFiles, limit)
	} else {
		// 3. Fetch dirs page (unless cursor already moved to files phase).
		if !hasCur || cur.Phase == "d" {
			dirs, moreDirs, err := s.queryDirsPage(ctx, project, prefix, parentKey, rem, cur, hasCur, sortOrder, includeSystem)
			if err != nil {
				return DirPage{}, err
			}
			out.Dirs = dirs
			rem -= len(dirs)
			if len(dirs) > 0 {
				last := dirs[len(dirs)-1]
				lu, lns := opUnixNsec(last.Time)
				lastCur = dirCursor{Phase: "d", Path: last.Path + "/", Unix: lu, Nsec: lns}
			}
			if moreDirs && rem == 0 {
				hasMore = true
			}
		}

		// 4. Fetch files page if budget remains and direct files exist.
		if rem > 0 && totalFiles > 0 {
			fCur := cur
			hasFCur := hasCur && cur.Phase == "f"
			files, moreFiles, err := s.queryFilesPage(ctx, project, prefix, parentKey, rem, fCur, hasFCur, sortOrder, includeSystem, foldedCopies, conflictCounts)
			if err != nil {
				return DirPage{}, err
			}
			out.Files = files
			if len(files) > 0 {
				last := files[len(files)-1]
				lu, lns := opUnixNsec(last.Time)
				lastCur = dirCursor{Phase: "f", Path: last.Path, Unix: lu, Nsec: lns}
			}
			hasMore = moreFiles
		} else if !hasMore && fileCount > 0 {
			// Exactly hit limit on the last dir, and files still remain.
			hasMore = true
		}
	}

	out.HasMore = hasMore
	if hasMore && lastCur.Phase != "" {
		out.NextCursor = encodeDirCursor(lastCur)
	}
	return out, nil
}

func mergeRecentDirAndFiles(dirs []DirListDir, moreDirs bool, files []DirListFile, moreFiles bool, limit int) ([]DirListDir, []DirListFile, dirCursor, bool) {
	outDirs := make([]DirListDir, 0, min(len(dirs), limit))
	outFiles := make([]DirListFile, 0, min(len(files), limit))
	di, fi, picked := 0, 0, 0
	var lastCur dirCursor
	for picked < limit && (di < len(dirs) || fi < len(files)) {
		var pickDir bool
		if di < len(dirs) && fi < len(files) {
			du, dns := opUnixNsec(dirs[di].Time)
			fu, fns := opUnixNsec(files[fi].Time)
			if du != fu {
				pickDir = du > fu
			} else {
				// Equal timestamp sorts directories before files.
				pickDir = dns >= fns
			}
		} else {
			pickDir = di < len(dirs)
		}
		if pickDir {
			d := dirs[di]
			di++
			outDirs = append(outDirs, d)
			du, dns := opUnixNsec(d.Time)
			lastCur = dirCursor{Phase: "d", Path: d.Path + "/", Unix: du, Nsec: dns}
		} else {
			f := files[fi]
			fi++
			outFiles = append(outFiles, f)
			fu, fns := opUnixNsec(f.Time)
			lastCur = dirCursor{Phase: "f", Path: f.Path, Unix: fu, Nsec: fns}
		}
		picked++
	}
	hasMore := (di < len(dirs)) || moreDirs || (fi < len(files)) || moreFiles
	return outDirs, outFiles, lastCur, hasMore
}

func (s *OpStore) dirConflictSummary(ctx context.Context, project, prefix, parentKey string) (folded map[string]bool, counts map[string]int, foldedPlain, foldedSys int, err error) {
	folded = map[string]bool{}
	counts = map[string]int{}
	var b strings.Builder
	args := []any{project, parentKey}
	b.WriteString(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND parent_dir = ? AND path LIKE '%.bdrive-conflict-%'`)
	if prefix != "" {
		b.WriteString(` AND path >= ? AND path < ?`)
		args = append(args, sqlPathKey(prefix), sqlPathKey(prefixUpper(prefix)))
	}
	rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	var candidates [][2]string // [copyPath, origPath]
	var originals []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, nil, 0, 0, err
		}
		p := decodeSQLPathKey(raw)
		if prefix != "" && !strings.HasPrefix(p, prefix) {
			continue
		}
		tail := strings.TrimPrefix(p, prefix)
		if strings.ContainsRune(tail, '/') {
			continue // not a direct child of prefix
		}
		orig, _, _, ok := parseConflictPath(p)
		if !ok {
			continue
		}
		candidates = append(candidates, [2]string{p, orig})
		originals = append(originals, orig)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, 0, 0, err
	}
	rows.Close()
	if len(candidates) == 0 {
		return folded, counts, 0, 0, nil
	}
	liveOrig, err := s.ExistingLivePaths(ctx, project, originals)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	for _, pair := range candidates {
		cp, orig := pair[0], pair[1]
		if !liveOrig[orig] {
			continue
		}
		folded[cp] = true
		counts[orig]++
		if isSystemName(stdpath.Base(cp)) {
			foldedSys++
		} else {
			foldedPlain++
		}
	}
	return folded, counts, foldedPlain, foldedSys, nil
}

func (s *OpStore) queryDirsPage(ctx context.Context, project, prefix, parentKey string, limit int, cur dirCursor, hasCur bool, sortOrder string, includeSystem bool) ([]DirListDir, bool, error) {
	if limit <= 0 {
		return []DirListDir{}, false, nil
	}
	var b strings.Builder
	args := []any{project, parentKey}
	b.WriteString(`SELECT dir_path, direct_items, latest_unix, latest_nsec FROM project_dirs WHERE project = ? AND parent_dir = ?`)
	if !includeSystem {
		b.WriteString(` AND NOT ((dir_path >= ? AND dir_path < ?) OR dir_path = ?)`)
		args = append(args, prefix+".", prefix+"/", prefix+"_lint.py/")
	}
	if hasCur {
		curKey := sqlPathKey(cur.Path)
		if sortOrder == "recent" {
			if cur.Phase == "f" {
				// Equal-timestamp dirs were emitted before equal-timestamp files.
				b.WriteString(` AND latest_unix <= ? AND (latest_unix < ? OR (latest_unix = ? AND latest_nsec < ?))`)
				args = append(args, cur.Unix, cur.Unix, cur.Unix, int(cur.Nsec))
			} else {
				b.WriteString(` AND latest_unix <= ? AND (latest_unix < ? OR (latest_unix = ? AND (latest_nsec < ? OR (latest_nsec = ? AND dir_path > ?))))`)
				args = append(args, cur.Unix, cur.Unix, cur.Unix, int(cur.Nsec), int(cur.Nsec), curKey)
			}
		} else {
			b.WriteString(` AND dir_path > ?`)
			args = append(args, curKey)
		}
	}
	if sortOrder == "recent" {
		b.WriteString(` ORDER BY latest_unix DESC, latest_nsec DESC, dir_path ASC LIMIT ?`)
	} else {
		b.WriteString(` ORDER BY dir_path ASC LIMIT ?`)
	}
	args = append(args, limit+1)

	rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]DirListDir, 0, min(limit, 64))
	hasMore := false
	for rows.Next() {
		var rawDir string
		var cnt, lu int64
		var lns int32
		if err := rows.Scan(&rawDir, &cnt, &lu, &lns); err != nil {
			return nil, false, err
		}
		if len(out) == limit {
			hasMore = true
			break
		}
		d := decodeSQLPathKey(rawDir)
		noSlash := strings.TrimSuffix(d, "/")
		out = append(out, DirListDir{
			Name:      stdpath.Base(noSlash),
			Path:      noSlash,
			ItemCount: cnt,
			Time:      timeFromUnixNsec(lu, lns),
		})
	}
	return out, hasMore, rows.Err()
}

func (s *OpStore) queryFilesPage(ctx context.Context, project, prefix, parentKey string, limit int, cur dirCursor, hasCur bool, sortOrder string, includeSystem bool, foldedCopies map[string]bool, conflictCounts map[string]int) ([]DirListFile, bool, error) {
	if limit <= 0 {
		return []DirListFile{}, false, nil
	}
	out := make([]DirListFile, 0, min(limit, 64))
	scanBatch := min(max(limit+len(foldedCopies)+8, 32), 600)
	curState := cur
	hasState := hasCur

	for {
		var b strings.Builder
		args := []any{project, parentKey}
		fromTbl := `project_files`
		if s.d == dialectSQLite && sortOrder != "recent" {
			fromTbl = `project_files INDEXED BY idx_pfiles_live_parent`
		}
		b.WriteString(`SELECT ` + liveFileCols + `, COALESCE(op_unix, 0), COALESCE(op_nsec, 0) FROM ` + fromTbl + ` WHERE project = ? AND deleted = 0 AND parent_dir = ?`)
		if !includeSystem {
			b.WriteString(` AND NOT ((path >= ? AND path < ?) OR path = ?)`)
			args = append(args, prefix+".", prefix+"/", prefix+"_lint.py")
		}
		if hasState {
			curKey := sqlPathKey(curState.Path)
			if sortOrder == "recent" {
				if curState.Phase == "d" {
					// Equal-timestamp files follow equal-timestamp dirs.
					b.WriteString(` AND COALESCE(op_unix, 0) <= ? AND (COALESCE(op_unix, 0) < ? OR (COALESCE(op_unix, 0) = ? AND COALESCE(op_nsec, 0) <= ?))`)
					args = append(args, curState.Unix, curState.Unix, curState.Unix, int(curState.Nsec))
				} else {
					b.WriteString(` AND COALESCE(op_unix, 0) <= ? AND (COALESCE(op_unix, 0) < ? OR (COALESCE(op_unix, 0) = ? AND (COALESCE(op_nsec, 0) < ? OR (COALESCE(op_nsec, 0) = ? AND path > ?))))`)
					args = append(args, curState.Unix, curState.Unix, curState.Unix, int(curState.Nsec), int(curState.Nsec), curKey)
				}
			} else {
				b.WriteString(` AND path > ?`)
				args = append(args, curKey)
			}
		}
		if sortOrder == "recent" {
			b.WriteString(` ORDER BY op_unix DESC, op_nsec DESC, path ASC LIMIT ?`)
		} else {
			b.WriteString(` ORDER BY parent_dir ASC, path ASC LIMIT ?`)
		}
		args = append(args, scanBatch)

		rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return nil, false, err
		}
		fetched := 0
		var lastRow dirCursor
		hitMore := false
		for rows.Next() {
			var pKey, opTime string
			var mode, ou, ons int64
			var fi FileInfo
			if err := rows.Scan(
				&pKey, &fi.Blob, &fi.Size, &mode, &fi.Link, &opTime,
				&fi.User, &fi.UserName, &fi.Author, &fi.Device, &fi.DeviceID, &fi.Lamport, &fi.Seq,
				&ou, &ons,
			); err != nil {
				rows.Close()
				return nil, false, err
			}
			fetched++
			p := decodeSQLPathKey(pKey)
			if opTime != "" {
				fi.Time, _ = time.Parse(time.RFC3339Nano, opTime)
			} else {
				fi.Time = timeFromUnixNsec(ou, int32(ons))
			}
			lastRow = dirCursor{Phase: "f", Path: p, Unix: ou, Nsec: int32(ons)}
			name := stdpath.Base(p)
			if !includeSystem && isSystemName(name) {
				continue
			}
			if foldedCopies[p] {
				continue
			}
			if len(out) == limit {
				hitMore = true
				break
			}
			out = append(out, DirListFile{
				Name:          name,
				Path:          p,
				Size:          fi.Size,
				Time:          fi.Time,
				User:          fi.User,
				UserName:      fi.UserName,
				Author:        fi.Author,
				Device:        fi.Device,
				Link:          fi.Link,
				ConflictCount: conflictCounts[p],
			})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, false, err
		}
		rows.Close()
		if hitMore {
			return out, true, nil
		}
		if fetched < scanBatch {
			return out, false, nil
		}
		curState = lastRow
		hasState = true
	}
}

func (s *OpStore) loadVisibleFilesUnderPrefix(ctx context.Context, project, prefix string, vis pathFilter) (map[string]FileInfo, error) {
	out := make(map[string]FileInfo)
	err := s.ScanLiveFilesKeyset(ctx, project, prefix, vis, func(p string, fi FileInfo) (bool, error) {
		if prefix != "" && !strings.HasPrefix(p, prefix) {
			return false, nil
		}
		out[p] = fi
		return false, nil
	})
	return out, err
}

// buildDirPageFromFiles builds a DirPage strictly from an in-memory map of
// visible files (used by DirSource, Desktop volumesBackend, and S2 when vis.hides()).
func buildDirPageFromFiles(prefix string, files map[string]FileInfo, limit int, cur dirCursor, hasCur bool, sortOrder string, includeSystem bool) DirPage {
	type dirInfo struct {
		direct int64
		latest time.Time
	}
	dirsMap := make(map[string]*dirInfo)
	ensureDir := func(d string) *dirInfo {
		if cur, ok := dirsMap[d]; ok {
			return cur
		}
		di := &dirInfo{}
		dirsMap[d] = di
		return di
	}

	// Track immediate subdirs of prefix, plus their direct item counts and subtree latest time.
	subSubDirs := make(map[string]map[string]bool) // childDir -> set of its direct subdir names
	subDirectFiles := make(map[string]int64)
	directFiles := make(map[string]FileInfo)

	for p, fi := range files {
		if prefix != "" && !strings.HasPrefix(p, prefix) {
			continue
		}
		tail := strings.TrimPrefix(p, prefix)
		slash := strings.IndexByte(tail, '/')
		if slash < 0 {
			directFiles[p] = fi
			continue
		}
		childDir := prefix + tail[:slash+1]
		di := ensureDir(childDir)
		if fi.Time.After(di.latest) {
			di.latest = fi.Time
		}
		rest := tail[slash+1:]
		if subSlash := strings.IndexByte(rest, '/'); subSlash < 0 {
			subDirectFiles[childDir]++
		} else {
			m := subSubDirs[childDir]
			if m == nil {
				m = map[string]bool{}
				subSubDirs[childDir] = m
			}
			m[rest[:subSlash+1]] = true
		}
	}

	// Fold conflict copies in directFiles.
	folded := make(map[string]bool)
	conflictCounts := make(map[string]int)
	for p := range directFiles {
		orig, _, _, ok := parseConflictPath(p)
		if ok {
			if _, exists := directFiles[orig]; exists {
				folded[p] = true
				conflictCounts[orig]++
			}
		}
	}

	var allDirs []DirListDir
	hasSystem := false
	for d, di := range dirsMap {
		noSlash := strings.TrimSuffix(d, "/")
		name := stdpath.Base(noSlash)
		sys := isSystemName(name)
		if sys {
			hasSystem = true
			if !includeSystem {
				continue
			}
		}
		cnt := subDirectFiles[d] + int64(len(subSubDirs[d]))
		allDirs = append(allDirs, DirListDir{
			Name:      name,
			Path:      noSlash,
			ItemCount: cnt,
			Time:      di.latest,
		})
	}

	var allFiles []DirListFile
	for p, fi := range directFiles {
		if folded[p] {
			continue
		}
		name := stdpath.Base(p)
		sys := isSystemName(name)
		if sys {
			hasSystem = true
			if !includeSystem {
				continue
			}
		}
		allFiles = append(allFiles, DirListFile{
			Name:          name,
			Path:          p,
			Size:          fi.Size,
			Time:          fi.Time,
			User:          fi.User,
			UserName:      fi.UserName,
			Author:        fi.Author,
			Device:        fi.Device,
			Link:          fi.Link,
			ConflictCount: conflictCounts[p],
		})
	}

	if sortOrder == "recent" {
		sort.Slice(allDirs, func(i, j int) bool {
			ui, nsi := opUnixNsec(allDirs[i].Time)
			uj, nsj := opUnixNsec(allDirs[j].Time)
			if ui != uj {
				return ui > uj
			}
			if nsi != nsj {
				return nsi > nsj
			}
			return allDirs[i].Path+"/" < allDirs[j].Path+"/"
		})
		sort.Slice(allFiles, func(i, j int) bool {
			ui, nsi := opUnixNsec(allFiles[i].Time)
			uj, nsj := opUnixNsec(allFiles[j].Time)
			if ui != uj {
				return ui > uj
			}
			if nsi != nsj {
				return nsi > nsj
			}
			return allFiles[i].Path < allFiles[j].Path
		})
	} else {
		sort.Slice(allDirs, func(i, j int) bool { return allDirs[i].Path < allDirs[j].Path })
		sort.Slice(allFiles, func(i, j int) bool { return allFiles[i].Path < allFiles[j].Path })
	}

	out := DirPage{
		Prefix:    prefix,
		DirCount:  len(allDirs),
		FileCount: len(allFiles),
		HasSystem: hasSystem,
		Dirs:      []DirListDir{},
		Files:     []DirListFile{},
	}

	dirAfterCur := func(d DirListDir) bool {
		if !hasCur {
			return true
		}
		dp := d.Path + "/"
		if sortOrder == "recent" {
			du, dns := opUnixNsec(d.Time)
			if du != cur.Unix {
				return du < cur.Unix
			}
			if dns != cur.Nsec {
				return dns < cur.Nsec
			}
			if cur.Phase == "f" {
				return false
			}
			return dp > cur.Path
		}
		if cur.Phase != "d" {
			return false
		}
		return dp > cur.Path
	}
	fileAfterCur := func(f DirListFile) bool {
		if !hasCur {
			return true
		}
		if sortOrder == "recent" {
			fu, fns := opUnixNsec(f.Time)
			if fu != cur.Unix {
				return fu < cur.Unix
			}
			if fns != cur.Nsec {
				return fns < cur.Nsec
			}
			if cur.Phase == "d" {
				return true
			}
			return f.Path > cur.Path
		}
		if cur.Phase != "f" {
			return true
		}
		return f.Path > cur.Path
	}

	if sortOrder == "recent" {
		candDirs := make([]DirListDir, 0, min(len(allDirs), limit))
		moreDirs := false
		for _, d := range allDirs {
			if !dirAfterCur(d) {
				continue
			}
			if len(candDirs) == limit {
				moreDirs = true
				break
			}
			candDirs = append(candDirs, d)
		}
		candFiles := make([]DirListFile, 0, min(len(allFiles), limit))
		moreFiles := false
		for _, f := range allFiles {
			if !fileAfterCur(f) {
				continue
			}
			if len(candFiles) == limit {
				moreFiles = true
				break
			}
			candFiles = append(candFiles, f)
		}
		var lastCur dirCursor
		out.Dirs, out.Files, lastCur, out.HasMore = mergeRecentDirAndFiles(candDirs, moreDirs, candFiles, moreFiles, limit)
		if out.HasMore && lastCur.Phase != "" {
			out.NextCursor = encodeDirCursor(lastCur)
		}
		return out
	}

	rem := limit
	var lastCur dirCursor
	moreDirs := false
	if !hasCur || cur.Phase == "d" {
		for _, d := range allDirs {
			if hasCur && !dirAfterCur(d) {
				continue
			}
			if rem == 0 {
				moreDirs = true
				break
			}
			out.Dirs = append(out.Dirs, d)
			rem--
			du, dns := opUnixNsec(d.Time)
			lastCur = dirCursor{Phase: "d", Path: d.Path + "/", Unix: du, Nsec: dns}
		}
	}
	moreFiles := false
	if rem > 0 {
		for _, f := range allFiles {
			if hasCur && cur.Phase == "f" && !fileAfterCur(f) {
				continue
			}
			if rem == 0 {
				moreFiles = true
				break
			}
			out.Files = append(out.Files, f)
			rem--
			fu, fns := opUnixNsec(f.Time)
			lastCur = dirCursor{Phase: "f", Path: f.Path, Unix: fu, Nsec: fns}
		}
	} else if !moreDirs {
		if len(allFiles) > 0 {
			moreFiles = true
		}
	}

	out.HasMore = moreDirs || moreFiles
	if out.HasMore && lastCur.Phase != "" {
		out.NextCursor = encodeDirCursor(lastCur)
	}
	return out
}

// ---- /resolve?stat=1 ----

type ResolveTwin struct {
	Path string `json:"path"`
	Kind string `json:"kind"` // "file" | "dir"
}

type ResolveStatResult struct {
	Kind           string        `json:"kind"` // "file"|"dir"|"symlink"|"nfc_redirect"|"nfc_ambiguous"|"moved"|"missing"
	Entry          any           `json:"entry,omitempty"`
	CanonicalPath  string        `json:"canonical_path,omitempty"`
	TargetKind     string        `json:"target_kind,omitempty"`
	NFCTwins       []ResolveTwin `json:"nfc_twins,omitempty"`
	CaseTwins      []ResolveTwin `json:"case_twins,omitempty"`
	MovedTo        string        `json:"moved_to,omitempty"`
	MovedKind      string        `json:"moved_kind,omitempty"`
	LinkInProject  *bool         `json:"link_in_project,omitempty"`
	ConflictCopies []string      `json:"conflict_copies,omitempty"`
	OriginalExists *bool         `json:"original_exists,omitempty"`
	Ancestors      []DirPage     `json:"ancestors,omitempty"`
}

func resolveSymlinkInProject(fromPath, target string) (string, bool) {
	if strings.HasPrefix(target, "/") {
		return "", false
	}
	parts := strings.Split(fromPath, "/")
	dir := parts[:max(0, len(parts)-1)]
	for _, seg := range strings.Split(target, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(dir) == 0 {
				return "", false
			}
			dir = dir[:len(dir)-1]
		} else {
			dir = append(dir, seg)
		}
	}
	if len(dir) == 0 {
		return "", false
	}
	return strings.Join(dir, "/"), true
}

func utf8PrefixUpper(p string) (string, bool) {
	if p == "" || !utf8.ValidString(p) {
		return "", false
	}
	r, size := utf8.DecodeLastRuneInString(p)
	if (r == utf8.RuneError && size <= 1) || r >= utf8.MaxRune {
		return "", false
	}
	next := r + 1
	if next == 0xD800 {
		next = 0xE000
	}
	return p[:len(p)-size] + string(next), true
}

func (s *OpStore) findConflictCopiesFor(ctx context.Context, project, origPath string, vis pathFilter) ([]string, error) {
	prefix := origPath + ".bdrive-conflict-"
	var rows *sql.Rows
	var err error
	if hi, ok := utf8PrefixUpper(prefix); ok {
		rows, err = s.r.QueryContext(ctx,
			s.q(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND path >= ? AND path < ? AND path LIKE '%.bdrive-conflict-%' ORDER BY path ASC`),
			project, sqlPathKey(prefix), sqlPathKey(hi),
		)
	} else {
		rows, err = s.r.QueryContext(ctx,
			s.q(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND path >= ? AND path LIKE '%.bdrive-conflict-%' ORDER BY path ASC`),
			project, sqlPathKey(prefix),
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		p := decodeSQLPathKey(raw)
		if !vis.canRead(p) {
			continue
		}
		if orig, _, _, ok := parseConflictPath(p); ok && orig == origPath {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

// HasConflictCopyWithBlob reports whether any live conflict copy of origPath
// (matching prefix origPath + ".bdrive-conflict-", regardless of actor slug length)
// currently holds wantBlob.
func (s *OpStore) HasConflictCopyWithBlob(ctx context.Context, project, origPath, wantBlob string) (bool, error) {
	prefix := origPath + ".bdrive-conflict-"
	var rows *sql.Rows
	var err error
	if hi, ok := utf8PrefixUpper(prefix); ok {
		rows, err = s.r.QueryContext(ctx,
			s.q(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND path >= ? AND path < ? AND blob = ?`),
			project, sqlPathKey(prefix), sqlPathKey(hi), wantBlob,
		)
	} else {
		rows, err = s.r.QueryContext(ctx,
			s.q(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND path >= ? AND blob = ?`),
			project, sqlPathKey(prefix), wantBlob,
		)
	}
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		if strings.HasPrefix(decodeSQLPathKey(raw), prefix) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *OpStore) findDirTwins(ctx context.Context, project, cleanPath string, vis pathFilter) (nfcDirs, caseDirs []string, err error) {
	segs := strings.Split(cleanPath, "/")
	type cand struct {
		prefix string
		exact  bool
	}
	cur := []cand{{prefix: "", exact: true}}
	for _, seg := range segs {
		if seg == "" {
			return nil, nil, nil
		}
		wantNFC := norm.NFC.String(seg)
		var next []cand
		for _, c := range cur {
			rows, qerr := s.r.QueryContext(ctx,
				s.q(`SELECT dir_path FROM project_dirs WHERE project = ? AND parent_dir = ?`),
				project, sqlPathKey(c.prefix),
			)
			if qerr != nil {
				return nil, nil, qerr
			}
			for rows.Next() {
				var raw string
				if serr := rows.Scan(&raw); serr != nil {
					rows.Close()
					return nil, nil, serr
				}
				dp := decodeSQLPathKey(raw)
				base := stdpath.Base(strings.TrimSuffix(dp, "/"))
				bn := norm.NFC.String(base)
				if bn == wantNFC {
					next = append(next, cand{prefix: dp, exact: c.exact})
				} else if strings.EqualFold(bn, wantNFC) {
					next = append(next, cand{prefix: dp, exact: false})
				}
			}
			if rerr := rows.Err(); rerr != nil {
				rows.Close()
				return nil, nil, rerr
			}
			rows.Close()
		}
		cur = next
		if len(cur) == 0 {
			break
		}
	}
	for _, c := range cur {
		noSlash := strings.TrimSuffix(c.prefix, "/")
		if noSlash == cleanPath {
			continue
		}
		if vis.hides() {
			hasVis, herr := s.HasLivePrefix(ctx, project, c.prefix, vis)
			if herr != nil {
				return nil, nil, herr
			}
			if !hasVis {
				continue
			}
		}
		if c.exact && norm.NFC.String(noSlash) == norm.NFC.String(cleanPath) {
			nfcDirs = append(nfcDirs, noSlash)
		} else {
			caseDirs = append(caseDirs, noSlash)
		}
	}
	sort.Strings(nfcDirs)
	sort.Strings(caseDirs)
	return nfcDirs, caseDirs, nil
}

func (s *OpStore) findFileTwins(ctx context.Context, project, p string, vis pathFilter) (nfcFiles, caseFiles []string, err error) {
	if err := s.backfillMissingPathFold(ctx, project); err != nil {
		return nil, nil, err
	}
	fold := pathFold(p)
	rows, err := s.r.QueryContext(ctx,
		s.q(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND path_fold = ? ORDER BY path ASC`),
		project, fold,
	)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	pn := norm.NFC.String(p)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, nil, err
		}
		cand := decodeSQLPathKey(raw)
		if cand == p || !vis.canRead(cand) {
			continue
		}
		cn := norm.NFC.String(cand)
		if cn == pn {
			nfcFiles = append(nfcFiles, cand)
		} else if strings.EqualFold(cn, pn) {
			caseFiles = append(caseFiles, cand)
		}
	}
	return nfcFiles, caseFiles, rows.Err()
}

func (s *OpStore) loadAncestorsPages(ctx context.Context, project, targetPath string, isDir bool, sortOrder string, vis pathFilter) ([]DirPage, error) {
	var prefixes []string
	prefixes = append(prefixes, "")
	for _, anc := range dirAncestorsLogical(targetPath) {
		prefixes = append(prefixes, anc)
	}
	if isDir {
		clean := strings.TrimSuffix(targetPath, "/")
		if clean != "" {
			dirPfx := clean + "/"
			if len(prefixes) == 0 || prefixes[len(prefixes)-1] != dirPfx {
				prefixes = append(prefixes, dirPfx)
			}
		}
	}
	out := make([]DirPage, 0, len(prefixes))
	for _, pfx := range prefixes {
		if pfx != "" && vis.hides() {
			hasVis, err := s.HasLivePrefix(ctx, project, pfx, vis)
			if err != nil {
				return nil, err
			}
			if !hasVis {
				continue
			}
		} else if pfx != "" {
			var one int
			err := s.r.QueryRowContext(ctx, s.q(`SELECT 1 FROM project_dirs WHERE project = ? AND dir_path = ?`), project, sqlPathKey(pfx)).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
		}
		pg, err := s.ListDirPage(ctx, project, pfx, 100, "", sortOrder, false, vis)
		if err != nil {
			return nil, err
		}
		out = append(out, pg)
	}
	return out, nil
}

func (s *OpStore) ResolveStat(ctx context.Context, project, p string, wantAncestors bool, sortOrder string, vis pathFilter) (ResolveStatResult, error) {
	if err := s.ensureDirsReady(ctx, project); err != nil {
		return ResolveStatResult{}, err
	}
	clean := strings.TrimSuffix(p, "/")

	// Check visibility first: neither file nor directory subpath can be read -> missing.
	fileReadable := vis.canRead(p)
	dirReadable := clean != "" && vis.canRead(clean+"/")

	// 1. Live file check.
	if fileReadable {
		fi, found, err := s.LiveFile(ctx, project, p)
		if err != nil {
			return ResolveStatResult{}, err
		}
		if found {
			copies, err := s.findConflictCopiesFor(ctx, project, p, vis)
			if err != nil {
				return ResolveStatResult{}, err
			}
			entry := DirListFile{
				Name:          stdpath.Base(p),
				Path:          p,
				Size:          fi.Size,
				Time:          fi.Time,
				User:          fi.User,
				UserName:      fi.UserName,
				Author:        fi.Author,
				Device:        fi.Device,
				Link:          fi.Link,
				ConflictCount: len(copies),
			}
			res := ResolveStatResult{
				Kind:  "file",
				Entry: entry,
			}
			if len(copies) > 0 {
				res.ConflictCopies = copies
			}
			if orig, _, _, isConflict := parseConflictPath(p); isConflict {
				origLive := false
				if vis.canRead(orig) {
					if _, ok, err := s.LiveFile(ctx, project, orig); err == nil && ok {
						origLive = true
					}
				}
				res.OriginalExists = &origLive
			}
			if fi.Link != "" {
				res.Kind = "symlink"
				inProj := false
				if target, ok := resolveSymlinkInProject(p, fi.Link); ok && vis.canRead(target) {
					if _, live, err := s.LiveFile(ctx, project, target); err == nil && live {
						inProj = true
					}
				}
				res.LinkInProject = &inProj
			}
			if wantAncestors {
				ancs, err := s.loadAncestorsPages(ctx, project, p, false, sortOrder, vis)
				if err != nil {
					return ResolveStatResult{}, err
				}
				res.Ancestors = ancs
			}
			return res, nil
		}
	}

	// 2. Live directory check (respecting subfolder grants inside denied parents).
	if clean != "" {
		dirKey := clean + "/"
		var isDir bool
		var dirItemCount int64
		var dirTime time.Time
		if !vis.hides() {
			var lu int64
			var lns int32
			err := s.r.QueryRowContext(ctx, s.q(`SELECT direct_items, latest_unix, latest_nsec FROM project_dirs WHERE project = ? AND dir_path = ?`),
				project, sqlPathKey(dirKey),
			).Scan(&dirItemCount, &lu, &lns)
			if err == nil {
				isDir = true
				dirTime = timeFromUnixNsec(lu, lns)
			} else if !errors.Is(err, sql.ErrNoRows) {
				return ResolveStatResult{}, err
			}
		} else {
			hasVis, err := s.HasLivePrefix(ctx, project, dirKey, vis)
			if err != nil {
				return ResolveStatResult{}, err
			}
			if hasVis {
				isDir = true
			}
		}
		if isDir {
			var ancs []DirPage
			if vis.hides() {
				visFiles, err := s.loadVisibleFilesUnderPrefix(ctx, project, dirKey, vis)
				if err != nil {
					return ResolveStatResult{}, err
				}
				subDirs := make(map[string]bool)
				var directFiles int64
				dirTime = time.Time{}
				for fp, fi := range visFiles {
					if !strings.HasPrefix(fp, dirKey) {
						continue
					}
					if fi.Time.After(dirTime) {
						dirTime = fi.Time
					}
					tail := strings.TrimPrefix(fp, dirKey)
					if slash := strings.IndexByte(tail, '/'); slash < 0 {
						directFiles++
					} else {
						subDirs[tail[:slash+1]] = true
					}
				}
				dirItemCount = directFiles + int64(len(subDirs))
			}
			if wantAncestors {
				var aerr error
				ancs, aerr = s.loadAncestorsPages(ctx, project, clean, true, sortOrder, vis)
				if aerr != nil {
					return ResolveStatResult{}, aerr
				}
			}
			return ResolveStatResult{
				Kind:          "dir",
				CanonicalPath: clean,
				Entry: DirListDir{
					Name:      stdpath.Base(clean),
					Path:      clean,
					ItemCount: dirItemCount,
					Time:      dirTime,
				},
				Ancestors: ancs,
			}, nil
		}
	}

	// 3. NFC & case twins.
	nfcFiles, caseFiles, err := s.findFileTwins(ctx, project, p, vis)
	if err != nil {
		return ResolveStatResult{}, err
	}
	var nfcDirs, caseDirs []string
	if clean != "" {
		nfcDirs, caseDirs, err = s.findDirTwins(ctx, project, clean, vis)
		if err != nil {
			return ResolveStatResult{}, err
		}
	}
	var nfcTwins []ResolveTwin
	for _, d := range nfcDirs {
		nfcTwins = append(nfcTwins, ResolveTwin{Path: d, Kind: "dir"})
	}
	for _, f := range nfcFiles {
		nfcTwins = append(nfcTwins, ResolveTwin{Path: f, Kind: "file"})
	}
	var caseTwins []ResolveTwin
	for _, d := range caseDirs {
		caseTwins = append(caseTwins, ResolveTwin{Path: d, Kind: "dir"})
	}
	for _, f := range caseFiles {
		caseTwins = append(caseTwins, ResolveTwin{Path: f, Kind: "file"})
	}

	if len(nfcTwins) == 1 {
		tw := nfcTwins[0]
		res := ResolveStatResult{
			Kind:          "nfc_redirect",
			CanonicalPath: tw.Path,
			TargetKind:    tw.Kind,
			CaseTwins:     caseTwins,
		}
		if wantAncestors {
			ancs, err := s.loadAncestorsPages(ctx, project, tw.Path, tw.Kind == "dir", sortOrder, vis)
			if err != nil {
				return ResolveStatResult{}, err
			}
			res.Ancestors = ancs
		}
		return res, nil
	}
	if len(nfcTwins) > 1 {
		return ResolveStatResult{
			Kind:      "nfc_ambiguous",
			NFCTwins:  nfcTwins,
			CaseTwins: caseTwins,
		}, nil
	}

	// 4. Moved check (strictly visibility-gated on both source and destination).
	if fileReadable {
		to, ok, err := s.ResolveForward(ctx, project, p)
		if err != nil {
			return ResolveStatResult{}, err
		}
		if ok && vis.canRead(to) {
			res := ResolveStatResult{
				Kind:      "moved",
				MovedTo:   to,
				MovedKind: "file",
				CaseTwins: caseTwins,
			}
			if wantAncestors {
				ancs, err := s.loadAncestorsPages(ctx, project, to, false, sortOrder, vis)
				if err != nil {
					return ResolveStatResult{}, err
				}
				res.Ancestors = ancs
			}
			return res, nil
		}
	}
	if dirReadable {
		to, ok, err := s.ResolveFolder(ctx, project, p)
		if err != nil {
			return ResolveStatResult{}, err
		}
		if ok && vis.canRead(strings.TrimSuffix(to, "/")+"/") {
			res := ResolveStatResult{
				Kind:      "moved",
				MovedTo:   to,
				MovedKind: "folder",
				CaseTwins: caseTwins,
			}
			if wantAncestors {
				ancs, err := s.loadAncestorsPages(ctx, project, to, true, sortOrder, vis)
				if err != nil {
					return ResolveStatResult{}, err
				}
				res.Ancestors = ancs
			}
			return res, nil
		}
	}

	// 5. Missing.
	res := ResolveStatResult{
		Kind:      "missing",
		CaseTwins: caseTwins,
	}
	if wantAncestors && clean != "" {
		ancs, err := s.loadAncestorsPages(ctx, project, clean, false, sortOrder, vis)
		if err != nil {
			return ResolveStatResult{}, err
		}
		if len(ancs) > 0 {
			res.Ancestors = ancs
		}
	}
	return res, nil
}

// ---- /search ----

type SearchDirHit struct {
	Name   string     `json:"name"`
	Path   string     `json:"path"`
	Score  float64    `json:"score"`
	Ranges []fzyRange `json:"ranges"`
}

type SearchFileHit struct {
	Name   string     `json:"name"`
	Path   string     `json:"path"`
	Score  float64    `json:"score"`
	Ranges []fzyRange `json:"ranges"`
	Size   int64      `json:"size,omitempty"`
	Time   time.Time  `json:"time,omitzero"`
	User   string     `json:"user,omitempty"`
	Author string     `json:"author,omitempty"`
	Device string     `json:"device,omitempty"`
	Link   string     `json:"link,omitempty"`
}

type SearchResult struct {
	Query     string          `json:"query"`
	Dirs      []SearchDirHit  `json:"dirs"`
	Files     []SearchFileHit `json:"files"`
	DirCount  int             `json:"dir_count"`
	FileCount int             `json:"file_count"`
}

func (s *OpStore) SearchPaths(ctx context.Context, project, query, prefix, kind string, limitDirs, limitFiles int, nameOnly bool, vis pathFilter) (SearchResult, error) {
	out := SearchResult{
		Query: query,
		Dirs:  []SearchDirHit{},
		Files: []SearchFileHit{},
	}
	fq, ok := parseFzyQuery(query)
	if !ok {
		return out, nil
	}
	if err := s.ensureDirsReady(ctx, project); err != nil {
		return out, err
	}
	if err := s.backfillMissingPathFold(ctx, project); err != nil {
		return out, err
	}

	// Choose the longest token for SQL candidate narrowing.
	anchorTok := fq.tokens[0].text
	for _, t := range fq.tokens[1:] {
		if len(t.text) > len(anchorTok) {
			anchorTok = t.text
		}
	}
	anchorFold := pathFold(string(anchorTok))

	wantDirs := kind == "all" || kind == "dir"
	wantFiles := kind == "all" || kind == "file"

	if !utf8.ValidString(prefix) {
		files, err := s.loadVisibleFilesUnderPrefix(ctx, project, prefix, vis)
		if err != nil {
			return out, err
		}
		return searchFromFiles(query, prefix, kind, limitDirs, limitFiles, nameOnly, files), nil
	}

	// 1. Directory candidates from project_dirs.
	if wantDirs && limitDirs > 0 {
		var candDirs []string
		if vis.hides() {
			files, err := s.loadVisibleFilesUnderPrefix(ctx, project, prefix, vis)
			if err != nil {
				return out, err
			}
			seen := map[string]bool{}
			for p := range files {
				for _, anc := range dirAncestorsLogical(p) {
					if prefix != "" && (!strings.HasPrefix(anc, prefix) || anc == prefix) {
						continue
					}
					noSlash := strings.TrimSuffix(anc, "/")
					if !seen[noSlash] {
						seen[noSlash] = true
						candDirs = append(candDirs, noSlash)
					}
				}
			}
		} else {
			var b strings.Builder
			args := []any{project}
			b.WriteString(`SELECT dir_path FROM project_dirs WHERE project = ?`)
			if prefix != "" {
				b.WriteString(` AND dir_path >= ? AND dir_path < ? AND dir_path <> ?`)
				args = append(args, sqlPathKey(prefix), sqlPathKey(prefixUpper(prefix)), sqlPathKey(prefix))
			}
			rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return out, err
			}
			for rows.Next() {
				var raw string
				if err := rows.Scan(&raw); err != nil {
					rows.Close()
					return out, err
				}
				d := decodeSQLPathKey(raw)
				if prefix != "" && (!strings.HasPrefix(d, prefix) || d == prefix) {
					continue
				}
				candDirs = append(candDirs, strings.TrimSuffix(d, "/"))
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return out, err
			}
			rows.Close()
		}
		sort.Strings(candDirs)
		hits, total := fzySearch(query, candDirs, limitDirs, nameOnly)
		out.DirCount = total
		for _, h := range hits {
			p := candDirs[h.index]
			out.Dirs = append(out.Dirs, SearchDirHit{
				Name:   stdpath.Base(p),
				Path:   p,
				Score:  h.score,
				Ranges: h.ranges,
			})
		}
	}

	// 2. File candidates: Tier-1 base_fold prefix + Tier-2 path_fold substring + Tier-3 subsequence/typo fallback.
	if wantFiles && limitFiles > 0 {
		candSet := make(map[string]FileInfo)
		addRows := func(rows *sql.Rows) error {
			for rows.Next() {
				p, fi, err := scanLiveFileRow(rows)
				if err != nil {
					return err
				}
				if prefix != "" && !strings.HasPrefix(p, prefix) {
					continue
				}
				if vis.hides() && !vis.canRead(p) {
					continue
				}
				candSet[p] = fi
			}
			return rows.Err()
		}

		// Tier-1: base_fold prefix via idx_pfiles_live_base_fold.
		if anchorFold != "" {
			var b strings.Builder
			args := []any{project, anchorFold}
			b.WriteString(`SELECT ` + liveFileCols + ` FROM project_files WHERE project = ? AND deleted = 0 AND base_fold >= ?`)
			if hi, ok := utf8PrefixUpper(anchorFold); ok {
				b.WriteString(` AND base_fold < ?`)
				args = append(args, hi)
			}
			if prefix != "" {
				b.WriteString(` AND path >= ? AND path < ?`)
				args = append(args, sqlPathKey(prefix), sqlPathKey(prefixUpper(prefix)))
			}
			appendVisiblePathSQL(&b, &args, "path", vis)
			b.WriteString(` LIMIT 2000`)
			rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return out, err
			}
			if err := addRows(rows); err != nil {
				rows.Close()
				return out, err
			}
			rows.Close()
		}

		// Tier-2: path_fold substring via idx_pfiles_live_fold (or base_fold when nameOnly).
		if anchorFold != "" {
			foldCol := "path_fold"
			if nameOnly {
				foldCol = "base_fold"
			}
			if s.d == dialectSQLite && prefix == "" {
				// Encourage SQLite to scan the partial index (project, foldCol) rather than
				// performing 136k random heap fetches across project_files.
				var b strings.Builder
				args := []any{project, anchorFold}
				b.WriteString(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND INSTR(` + foldCol + `, ?) > 0`)
				appendVisiblePathSQL(&b, &args, "path", vis)
				b.WriteString(` ORDER BY ` + foldCol + ` LIMIT 2000`)
				rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
				if err != nil {
					return out, err
				}
				var matched []string
				for rows.Next() {
					var raw string
					if err := rows.Scan(&raw); err != nil {
						rows.Close()
						return out, err
					}
					p := decodeSQLPathKey(raw)
					if vis.hides() && !vis.canRead(p) {
						continue
					}
					if _, exists := candSet[p]; !exists {
						matched = append(matched, p)
					}
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return out, err
				}
				rows.Close()
				if len(matched) > 0 {
					liveMap, err := s.LiveFilesBatch(ctx, project, matched, vis)
					if err != nil {
						return out, err
					}
					for p, fi := range liveMap {
						candSet[p] = fi
					}
				}
			} else {
				var b strings.Builder
				args := []any{project, "%" + escapeLikeSQL(anchorFold) + "%"}
				b.WriteString(`SELECT ` + liveFileCols + ` FROM project_files WHERE project = ? AND deleted = 0 AND ` + foldCol + ` LIKE ? ESCAPE '\'`)
				if prefix != "" {
					b.WriteString(` AND path >= ? AND path < ?`)
					args = append(args, sqlPathKey(prefix), sqlPathKey(prefixUpper(prefix)))
				}
				appendVisiblePathSQL(&b, &args, "path", vis)
				b.WriteString(` LIMIT 2000`)
				rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
				if err != nil {
					return out, err
				}
				if err := addRows(rows); err != nil {
					rows.Close()
					return out, err
				}
				rows.Close()
			}
		}

		// Score Tier-1+2 candidates first, then fall back to Tier-3 subsequence search
		// only when validated fzy matches are fewer than limitFiles.
		hits, total, err := s.scoreSearchFiles(ctx, project, query, limitFiles, nameOnly, vis, candSet)
		if err != nil {
			return out, err
		}
		if len(hits) < limitFiles {
			foldCol := "path_fold"
			if nameOnly {
				foldCol = "base_fold"
			}
			patterns := subsequenceLikePatterns(fq.tokens)
			if len(patterns) > 0 {
				var b strings.Builder
				args := []any{project}
				b.WriteString(`SELECT ` + liveFileCols + ` FROM project_files WHERE project = ? AND deleted = 0 AND (`)
				for i, pat := range patterns {
					if i > 0 {
						b.WriteString(` OR `)
					}
					b.WriteString(foldCol + ` LIKE ? ESCAPE '\'`)
					args = append(args, pat)
				}
				b.WriteByte(')')
				if prefix != "" {
					b.WriteString(` AND path >= ? AND path < ?`)
					args = append(args, sqlPathKey(prefix), sqlPathKey(prefixUpper(prefix)))
				}
				appendVisiblePathSQL(&b, &args, "path", vis)
				b.WriteString(` LIMIT 2000`)
				rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
				if err != nil {
					return out, err
				}
				prevLen := len(candSet)
				if err := addRows(rows); err != nil {
					rows.Close()
					return out, err
				}
				rows.Close()
				if len(candSet) > prevLen {
					hits, total, err = s.scoreSearchFiles(ctx, project, query, limitFiles, nameOnly, vis, candSet)
					if err != nil {
						return out, err
					}
				}
			}
		}
		out.FileCount = total
		out.Files = hits
	}

	return out, nil
}

func (s *OpStore) scoreSearchFiles(ctx context.Context, project, query string, limitFiles int, nameOnly bool, vis pathFilter, candSet map[string]FileInfo) ([]SearchFileHit, int, error) {
	if len(candSet) == 0 {
		return []SearchFileHit{}, 0, nil
	}
	// Exclude folded conflict copies whose original exists (matching sidebar search).
	var conflictOrigs []string
	conflictCopyMap := make(map[string]string)
	for p := range candSet {
		if orig, _, _, ok := parseConflictPath(p); ok && vis.canRead(orig) {
			conflictCopyMap[p] = orig
			conflictOrigs = append(conflictOrigs, orig)
		}
	}
	var liveOrig map[string]bool
	if len(conflictOrigs) > 0 {
		var err error
		liveOrig, err = s.ExistingLivePaths(ctx, project, conflictOrigs)
		if err != nil {
			return nil, 0, err
		}
	}
	candPaths := make([]string, 0, len(candSet))
	for p := range candSet {
		if orig, isCopy := conflictCopyMap[p]; isCopy && liveOrig[orig] {
			continue
		}
		candPaths = append(candPaths, p)
	}
	sort.Strings(candPaths)

	hits, total := fzySearch(query, candPaths, limitFiles, nameOnly)
	files := make([]SearchFileHit, 0, len(hits))
	for _, h := range hits {
		p := candPaths[h.index]
		fi := candSet[p]
		files = append(files, SearchFileHit{
			Name:   stdpath.Base(p),
			Path:   p,
			Score:  h.score,
			Ranges: h.ranges,
			Size:   fi.Size,
			Time:   fi.Time,
			User:   fi.User,
			Author: fi.Author,
			Device: fi.Device,
			Link:   fi.Link,
		})
	}
	return files, total, nil
}

func subsequenceLikePatterns(tokens []fzyToken) []string {
	if len(tokens) == 0 {
		return nil
	}
	// Use the longest token for SQL LIKE subsequence filter (plus 1-char drops for typo tolerance).
	longest := tokens[0]
	for _, t := range tokens[1:] {
		if len(t.text) > len(longest.text) {
			longest = t
		}
	}
	toSubLike := func(rs []rune) string {
		var b strings.Builder
		b.WriteByte('%')
		for _, r := range rs {
			if b.Len() > 60 {
				break
			}
			folded := pathFold(string(r))
			b.WriteString(escapeLikeSQL(folded))
			b.WriteByte('%')
		}
		return b.String()
	}
	seen := map[string]bool{}
	var out []string
	add := func(rs []rune) {
		if len(rs) == 0 {
			return
		}
		p := toSubLike(rs)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	add(longest.text)
	for _, d := range longest.drops {
		add(d.text)
	}
	return out
}

func searchFromFiles(query, prefix, kind string, limitDirs, limitFiles int, nameOnly bool, files map[string]FileInfo) SearchResult {
	out := SearchResult{
		Query: query,
		Dirs:  []SearchDirHit{},
		Files: []SearchFileHit{},
	}
	if _, ok := parseFzyQuery(query); !ok {
		return out
	}
	if kind == "all" || kind == "dir" {
		dirSet := map[string]bool{}
		for p := range files {
			for _, anc := range dirAncestorsLogical(p) {
				if prefix != "" && (!strings.HasPrefix(anc, prefix) || anc == prefix) {
					continue
				}
				dirSet[strings.TrimSuffix(anc, "/")] = true
			}
		}
		candDirs := make([]string, 0, len(dirSet))
		for d := range dirSet {
			candDirs = append(candDirs, d)
		}
		sort.Strings(candDirs)
		hits, total := fzySearch(query, candDirs, limitDirs, nameOnly)
		out.DirCount = total
		for _, h := range hits {
			p := candDirs[h.index]
			out.Dirs = append(out.Dirs, SearchDirHit{
				Name:   stdpath.Base(p),
				Path:   p,
				Score:  h.score,
				Ranges: h.ranges,
			})
		}
	}
	if kind == "all" || kind == "file" {
		candPaths := make([]string, 0, len(files))
		for p := range files {
			if prefix != "" && !strings.HasPrefix(p, prefix) {
				continue
			}
			if orig, _, _, ok := parseConflictPath(p); ok {
				if _, exists := files[orig]; exists {
					continue
				}
			}
			candPaths = append(candPaths, p)
		}
		sort.Strings(candPaths)
		hits, total := fzySearch(query, candPaths, limitFiles, nameOnly)
		out.FileCount = total
		for _, h := range hits {
			p := candPaths[h.index]
			fi := files[p]
			out.Files = append(out.Files, SearchFileHit{
				Name:   stdpath.Base(p),
				Path:   p,
				Score:  h.score,
				Ranges: h.ranges,
				Size:   fi.Size,
				Time:   fi.Time,
				User:   fi.User,
				Author: fi.Author,
				Device: fi.Device,
				Link:   fi.Link,
			})
		}
	}
	return out
}

// ---- /summary ----

type SummaryConflict struct {
	Path     string    `json:"path"`
	Original string    `json:"original"`
	Device   string    `json:"device"`
	Time     time.Time `json:"time,omitzero"`
}

type SummaryFile struct {
	Live     bool      `json:"live"`
	Dir      bool      `json:"dir,omitempty"`
	User     string    `json:"user,omitempty"`
	UserName string    `json:"user_name,omitempty"`
	Author   string    `json:"author,omitempty"`
	Time     time.Time `json:"time,omitzero"`
	Size     int64     `json:"size,omitempty"`
}

type SummaryResult struct {
	FileCount      int64                  `json:"file_count"`
	LatestTime     *time.Time             `json:"latest_time,omitempty"`
	Conflicts      []SummaryConflict      `json:"conflicts"`
	Files          map[string]SummaryFile `json:"files"`
	FreshDirs      *map[string]int        `json:"fresh_dirs,omitempty"`
	FreshTruncated bool                   `json:"fresh_truncated,omitempty"`
}

func (s *OpStore) Summary(ctx context.Context, project string, paths []string, since time.Time, hasSince bool, vis pathFilter) (SummaryResult, error) {
	if err := s.ensureDirsReady(ctx, project); err != nil {
		return SummaryResult{}, err
	}
	out := SummaryResult{
		Conflicts: []SummaryConflict{},
		Files:     make(map[string]SummaryFile, len(paths)),
	}

	var raws []rawLiveEntry
	if vis.hides() {
		var err error
		raws, err = s.listRawLiveFiles(ctx, project, vis)
		if err != nil {
			return out, err
		}
	}

	// 1. file_count (exclude raw paths in SQL under vis.hides() and count filtered raws in Go).
	var bCnt strings.Builder
	argsCnt := []any{project}
	bCnt.WriteString(`SELECT COUNT(*) FROM project_files WHERE project = ? AND deleted = 0`)
	if vis.hides() {
		appendExcludeRawPathSQL(&bCnt, &argsCnt)
		appendVisiblePathSQL(&bCnt, &argsCnt, "path", vis)
	}
	var cnt int64
	if err := s.r.QueryRowContext(ctx, s.q(bCnt.String()), argsCnt...).Scan(&cnt); err != nil {
		return out, err
	}
	out.FileCount = cnt + int64(len(raws))

	// 2. latest_time strictly from live visible project_files (matching summaryFromFiles).
	var latest time.Time
	if !vis.hides() {
		var rootTime string
		var rootU, rootNs sql.NullInt64
		err := s.r.QueryRowContext(ctx,
			s.q(`SELECT op_time, op_unix, op_nsec FROM project_files WHERE project = ? AND deleted = 0 AND parent_dir = '' ORDER BY op_unix DESC NULLS LAST, op_nsec DESC NULLS LAST, path ASC LIMIT 1`),
			project,
		).Scan(&rootTime, &rootU, &rootNs)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
		if err == nil {
			if ts := parseLiveFileTime(rootTime, rootU, rootNs); ts.After(latest) {
				latest = ts
			}
		}
		var dirU, dirNs int64
		dErr := s.r.QueryRowContext(ctx,
			s.q(`SELECT latest_unix, latest_nsec FROM project_dirs WHERE project = ? AND parent_dir = '' ORDER BY latest_unix DESC, latest_nsec DESC, dir_path ASC LIMIT 1`),
			project,
		).Scan(&dirU, &dirNs)
		if dErr != nil && !errors.Is(dErr, sql.ErrNoRows) {
			return out, dErr
		}
		if dErr == nil {
			if dt := timeFromUnixNsec(dirU, int32(dirNs)); dt.After(latest) {
				latest = dt
			}
		}
	} else {
		_, visLatest, err := s.maxVisibleLiveTime(ctx, project, "", vis, raws)
		if err != nil {
			return out, err
		}
		latest = visLatest
	}
	if !latest.IsZero() {
		u := latest.UTC()
		out.LatestTime = &u
	}

	// 3. conflicts via idx_pfiles_live_conflicts.
	conflictFrom := `project_files`
	if s.d == dialectSQLite {
		conflictFrom = `project_files INDEXED BY idx_pfiles_live_conflicts`
	}
	cRows, err := s.r.QueryContext(ctx,
		s.q(`SELECT path, op_time FROM `+conflictFrom+` WHERE project = ? AND deleted = 0 AND path LIKE '%.bdrive-conflict-%' ORDER BY path ASC`),
		project,
	)
	if err != nil {
		return out, err
	}
	for cRows.Next() {
		var raw, opTime string
		if err := cRows.Scan(&raw, &opTime); err != nil {
			cRows.Close()
			return out, err
		}
		p := decodeSQLPathKey(raw)
		if !vis.canRead(p) {
			continue
		}
		orig, dev, _, ok := parseConflictPath(p)
		if !ok {
			continue
		}
		var ts time.Time
		if opTime != "" {
			ts, _ = time.Parse(time.RFC3339Nano, opTime)
		}
		out.Conflicts = append(out.Conflicts, SummaryConflict{
			Path: p, Original: orig, Device: dev, Time: ts,
		})
	}
	if err := cRows.Err(); err != nil {
		cRows.Close()
		return out, err
	}
	cRows.Close()

	// 4. requested paths batch lookup.
	if len(paths) > 0 {
		liveMap, err := s.LiveFilesBatch(ctx, project, paths, vis)
		if err != nil {
			return out, err
		}
		for _, p := range paths {
			if fi, ok := liveMap[p]; ok {
				out.Files[p] = SummaryFile{
					Live: true, User: fi.User, UserName: fi.UserName, Author: fi.Author,
					Time: fi.Time, Size: fi.Size,
				}
				continue
			}
			// Check if it is a visible live directory.
			clean := strings.TrimSuffix(p, "/")
			if clean != "" {
				dirKey := clean + "/"
				var isDir bool
				var dirTime time.Time
				if !vis.hides() {
					var lu int64
					var lns int32
					err := s.r.QueryRowContext(ctx, s.q(`SELECT latest_unix, latest_nsec FROM project_dirs WHERE project = ? AND dir_path = ?`),
						project, sqlPathKey(dirKey),
					).Scan(&lu, &lns)
					if err == nil {
						isDir = true
						dirTime = timeFromUnixNsec(lu, lns)
					} else if !errors.Is(err, sql.ErrNoRows) {
						return out, err
					}
				} else {
					var herr error
					isDir, dirTime, herr = s.maxVisibleLiveTime(ctx, project, dirKey, vis, raws)
					if herr != nil {
						return out, herr
					}
				}
				if isDir {
					out.Files[p] = SummaryFile{Live: true, Dir: true, Time: dirTime}
					continue
				}
			}
			out.Files[p] = SummaryFile{Live: false}
		}
	}

	// 5. fresh_dirs via keyset-paginated idx_jops_time + LiveFilesBatch liveness verification.
	// Only distinct, currently-live, visible files with fi.Time >= since count toward freshCap (1000),
	// so hidden ops, deletes, or repeated edits to one file never trigger starvation or false truncation.
	if hasSince {
		const freshCap = 1000
		const pageSize = 1000
		sinceUnix := since.UTC().Unix()
		sinceNsec := int32(since.UTC().Nanosecond())

		freshDirs := make(map[string]int)
		seenPath := make(map[string]bool)
		freshCount := 0
		var hasCur bool
		var curUnix int64
		var curNsec int32
		var curWin []byte
		stop := false

		for !stop {
			var b strings.Builder
			args := []any{project, sinceUnix}
			b.WriteString(`SELECT path, path_raw, kind, op_unix, op_nsec, win FROM journal_ops WHERE project = ? AND op_unix >= ?`)
			if hasCur {
				b.WriteString(` AND (op_unix < ? OR (op_unix = ? AND (op_nsec < ? OR (op_nsec = ? AND win < ?))))`)
				args = append(args, curUnix, curUnix, curNsec, curNsec, curWin)
			}
			appendVisibleJournalOpPathSQL(&b, &args, vis)
			b.WriteString(` ORDER BY op_unix DESC, op_nsec DESC, win DESC LIMIT ?`)
			args = append(args, pageSize)

			fRows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return out, err
			}
			fetched := 0
			batchCandidates := make([]string, 0, 128)
			for fRows.Next() {
				var p, raw, kind string
				var ou int64
				var ons int32
				var win []byte
				if err := fRows.Scan(&p, &raw, &kind, &ou, &ons, &win); err != nil {
					fRows.Close()
					return out, err
				}
				fetched++
				curUnix, curNsec = ou, ons
				curWin = append(curWin[:0], win...)
				hasCur = true
				if ou == sinceUnix && ons < sinceNsec {
					stop = true
					break
				}
				if kind == "delete" {
					continue
				}
				logical := decodeOpPath(p, raw)
				if seenPath[logical] {
					continue
				}
				seenPath[logical] = true
				if !vis.canRead(logical) {
					continue
				}
				batchCandidates = append(batchCandidates, logical)
			}
			if err := fRows.Err(); err != nil {
				fRows.Close()
				return out, err
			}
			fRows.Close()

			if len(batchCandidates) > 0 {
				liveMap, err := s.LiveFilesBatch(ctx, project, batchCandidates, vis)
				if err != nil {
					return out, err
				}
				for _, lp := range batchCandidates {
					fi, ok := liveMap[lp]
					if !ok || fi.Time.Before(since) {
						continue
					}
					if freshCount >= freshCap {
						out.FreshTruncated = true
						stop = true
						break
					}
					freshCount++
					for _, anc := range dirAncestorsLogical(lp) {
						freshDirs[anc]++
					}
				}
			}
			if fetched < pageSize {
				break
			}
		}
		out.FreshDirs = &freshDirs
	}

	return out, nil
}

// ---- OpStore.ResolveWikilinks ----

func parseLiveFileTime(opTime string, ou, ons sql.NullInt64) time.Time {
	if opTime != "" {
		if ts, err := time.Parse(time.RFC3339Nano, opTime); err == nil {
			return ts
		}
	}
	if ou.Valid && ons.Valid {
		return timeFromUnixNsec(ou.Int64, int32(ons.Int64))
	}
	return time.Time{}
}

// maxVisibleLiveTime returns whether any visible live file exists under dirKey
// (or anywhere in the project when dirKey == "") along with its maximum timestamp.
func (s *OpStore) maxVisibleLiveTime(ctx context.Context, project, dirKey string, vis pathFilter, raws []rawLiveEntry) (bool, time.Time, error) {
	var exists bool
	var latest time.Time
	for _, r := range raws {
		if dirKey == "" || strings.HasPrefix(r.path, dirKey) {
			exists = true
			if r.fi.Time.After(latest) {
				latest = r.fi.Time
			}
		}
	}
	if dirKey != "" && !utf8.ValidString(dirKey) {
		return exists, latest, nil
	}

	var bMax strings.Builder
	argsMax := []any{project}
	bMax.WriteString(`SELECT MAX(COALESCE(op_unix, 0)) FROM project_files WHERE project = ? AND deleted = 0`)
	if dirKey != "" {
		bMax.WriteString(` AND path >= ? AND path < ?`)
		argsMax = append(argsMax, sqlPathKey(dirKey), sqlPathKey(prefixUpper(dirKey)))
	}
	appendExcludeRawPathSQL(&bMax, &argsMax)
	appendVisiblePathSQL(&bMax, &argsMax, "path", vis)
	var maxU sql.NullInt64
	if err := s.r.QueryRowContext(ctx, s.q(bMax.String()), argsMax...).Scan(&maxU); err != nil {
		return false, time.Time{}, err
	}
	if !maxU.Valid {
		return exists, latest, nil
	}

	var bRow strings.Builder
	argsRow := []any{project}
	bRow.WriteString(`SELECT path, op_time, op_unix, op_nsec FROM project_files WHERE project = ? AND deleted = 0`)
	if dirKey != "" {
		bRow.WriteString(` AND path >= ? AND path < ?`)
		argsRow = append(argsRow, sqlPathKey(dirKey), sqlPathKey(prefixUpper(dirKey)))
	}
	bRow.WriteString(` AND COALESCE(op_unix, 0) = ?`)
	argsRow = append(argsRow, maxU.Int64)
	appendExcludeRawPathSQL(&bRow, &argsRow)
	appendVisiblePathSQL(&bRow, &argsRow, "path", vis)
	rows, err := s.r.QueryContext(ctx, s.q(bRow.String()), argsRow...)
	if err != nil {
		return false, time.Time{}, err
	}
	matched := false
	for rows.Next() {
		var raw, opTime string
		var ou, ons sql.NullInt64
		if err := rows.Scan(&raw, &opTime, &ou, &ons); err != nil {
			rows.Close()
			return false, time.Time{}, err
		}
		if !vis.canRead(decodeSQLPathKey(raw)) {
			continue
		}
		matched = true
		exists = true
		if ts := parseLiveFileTime(opTime, ou, ons); ts.After(latest) {
			latest = ts
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, time.Time{}, err
	}
	rows.Close()
	if !matched {
		if err := s.ScanLiveFilesKeyset(ctx, project, dirKey, vis, func(fp string, fi FileInfo) (bool, error) {
			if dirKey == "" || strings.HasPrefix(fp, dirKey) {
				exists = true
				if fi.Time.After(latest) {
					latest = fi.Time
				}
			}
			return false, nil
		}); err != nil {
			return false, time.Time{}, err
		}
	}
	return exists, latest, nil
}

func (s *OpStore) ResolveWikilinks(ctx context.Context, project string, targets []string, vis pathFilter) (map[string]string, error) {
	links, _, _, err := s.ResolveWikilinksWithState(ctx, project, targets, vis)
	return links, err
}

// ResolveWikilinksWithState resolves wikilink targets and returns the exact
// (seq, rev) watermark observed within the same snapshot read transaction.
func (s *OpStore) ResolveWikilinksWithState(ctx context.Context, project string, targets []string, vis pathFilter) (map[string]string, int64, int64, error) {
	if len(targets) == 0 {
		return nil, 0, 0, nil
	}
	if err := s.ensureDirsReady(ctx, project); err != nil {
		return nil, 0, 0, err
	}
	if err := s.backfillMissingPathFold(ctx, project); err != nil {
		return nil, 0, 0, err
	}

	pathFoldsMap := make(map[string]struct{}, len(targets)*2)
	baseFoldsMap := make(map[string]struct{}, len(targets)*2)
	for _, target := range targets {
		raw := splitWikiFilePart(target)
		if raw == "" {
			continue
		}
		pathFoldsMap[pathFold(raw)] = struct{}{}
		if !strings.HasSuffix(strings.ToLower(raw), ".md") {
			pathFoldsMap[pathFold(raw+".md")] = struct{}{}
		}
		if !strings.ContainsRune(raw, '/') {
			baseFoldsMap[pathFold(raw)] = struct{}{}
			if !strings.HasSuffix(strings.ToLower(raw), ".md") {
				baseFoldsMap[pathFold(raw+".md")] = struct{}{}
			}
		}
	}

	tx, err := s.beginReadSnapshotTx(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	defer tx.Rollback()

	var seq, rev int64
	err = tx.QueryRowContext(ctx, s.q(`SELECT seq, rev FROM project_seq WHERE project = ?`), project).Scan(&seq, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		seq, rev = 0, 0
	} else if err != nil {
		return nil, 0, 0, err
	}

	candSet := make(map[string]struct{})
	queryCol := func(col string, keys []string) error {
		const chunk = 500
		for start := 0; start < len(keys); start += chunk {
			part := keys[start:min(start+chunk, len(keys))]
			var b strings.Builder
			args := make([]any, 0, 1+len(part))
			args = append(args, project)
			b.WriteString(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND ` + col + ` IN (`)
			for i, k := range part {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('?')
				args = append(args, k)
			}
			b.WriteByte(')')
			rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var raw string
				if err := rows.Scan(&raw); err != nil {
					rows.Close()
					return err
				}
				p := decodeSQLPathKey(raw)
				if vis.canRead(p) {
					candSet[p] = struct{}{}
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}
		return nil
	}

	if len(pathFoldsMap) > 0 {
		keys := make([]string, 0, len(pathFoldsMap))
		for k := range pathFoldsMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if err := queryCol("path_fold", keys); err != nil {
			return nil, 0, 0, err
		}
	}
	if len(baseFoldsMap) > 0 {
		keys := make([]string, 0, len(baseFoldsMap))
		for k := range baseFoldsMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if err := queryCol("base_fold", keys); err != nil {
			return nil, 0, 0, err
		}
	}

	cands := make([]string, 0, len(candSet))
	for p := range candSet {
		cands = append(cands, p)
	}
	sort.Strings(cands)
	return resolveWikiTargetsFromPaths(targets, cands), seq, rev, nil
}

// ---- /insights ----

const (
	insightsHotReads  = 10
	insightsStaleDays = 30
)

type InsightsStaleItem struct {
	Path     string    `json:"path"`
	Reads    int64     `json:"reads"`
	Human    int64     `json:"human"`
	Agent    int64     `json:"agent"`
	Share    int64     `json:"share"`
	Days     float64   `json:"days"`
	Time     time.Time `json:"time,omitzero"`
	User     string    `json:"user,omitempty"`
	UserName string    `json:"user_name,omitempty"`
	Author   string    `json:"author,omitempty"`
}

type InsightsFolderReads struct {
	Name  string `json:"name"`
	Reads int64  `json:"reads"`
	Fresh string `json:"fresh"` // "fresh" | "aging" | "stale"
}

type InsightsAgeRange struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

type InsightsFilePoint struct {
	Path     string    `json:"path"`
	Name     string    `json:"name,omitempty"`
	Human    int64     `json:"human"`
	Agent    int64     `json:"agent"`
	Share    int64     `json:"share"`
	Total    int64     `json:"total"`
	Days     float64   `json:"days"`
	Time     time.Time `json:"time,omitzero"`
	Size     int64     `json:"size,omitempty"`
	User     string    `json:"user,omitempty"`
	UserName string    `json:"user_name,omitempty"`
	Author   string    `json:"author,omitempty"`
	Editor   string    `json:"editor,omitempty"`
}

type InsightsOrphanPoint struct {
	Path  string `json:"path"`
	Human int64  `json:"human"`
	Agent int64  `json:"agent"`
	Share int64  `json:"share"`
	Total int64  `json:"total"`
}

type InsightsTreemapFolder struct {
	Key        string  `json:"key"`
	Label      string  `json:"label"`
	FileCount  int     `json:"file_count"`
	Reads      int64   `json:"reads"`
	Human      int64   `json:"human"`
	Agent      int64   `json:"agent"`
	Share      int64   `json:"share"`
	Value      int64   `json:"value"`
	Days       float64 `json:"days"`
	Danger     bool    `json:"danger"`
	StaleCount int     `json:"stale_count"`
}

type InsightsResponse struct {
	Scope          string                   `json:"scope"`
	Days           int                      `json:"days"`
	StaleHot       []InsightsStaleItem      `json:"stale_hot"`
	ReadsByFolder  []InsightsFolderReads    `json:"reads_by_folder"`
	ScopeIsDir     *bool                    `json:"scope_is_dir,omitempty"`
	TotalFiles     *int                     `json:"total_files,omitempty"`
	AgeRange       *InsightsAgeRange        `json:"age_range,omitempty"`
	ReadFiles      *[]InsightsFilePoint     `json:"read_files,omitempty"`
	Orphans        *[]InsightsOrphanPoint   `json:"orphans,omitempty"`
	TreemapFolders *[]InsightsTreemapFolder `json:"treemap_folders,omitempty"`
	DrillFiles     *[]InsightsFilePoint     `json:"drill_files,omitempty"`
}

func insightsFreshness(days *float64) string {
	if days == nil || *days > 30 {
		return "stale"
	}
	if *days > 7 {
		return "aging"
	}
	return "fresh"
}

func insightsDaysSince(t time.Time, now time.Time) (float64, bool) {
	if t.IsZero() {
		return 0, false
	}
	d := now.Sub(t).Hours() / 24.0
	if d < 0 {
		d = 0
	}
	return d, true
}

func insightsEditor(fi FileInfo) string {
	if fi.UserName != "" {
		return fi.UserName
	}
	if fi.User != "" {
		return fi.User
	}
	return fi.Author
}

func insightsGroupKey(p, base string) string {
	depth := 0
	if base != "" {
		depth = len(strings.Split(base, "/"))
	}
	parts := strings.Split(p, "/")
	if len(parts) <= 1 {
		return ""
	}
	dirs := parts[:len(parts)-1]
	if len(dirs) > depth+2 {
		dirs = dirs[:depth+2]
	}
	return strings.Join(dirs, "/")
}

func insightsMedianFloat(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	cp := append([]float64(nil), xs...)
	sort.Float64s(cp)
	return cp[len(cp)/2]
}

func (s *OpStore) Insights(ctx context.Context, project, scope string, days int, drill string, hasDrill bool, mode string, heat map[string]HeatEntry, vis pathFilter, now time.Time) (InsightsResponse, error) {
	if err := s.ensureDirsReady(ctx, project); err != nil {
		return InsightsResponse{}, err
	}
	out := InsightsResponse{
		Scope:         scope,
		Days:          days,
		StaleHot:      []InsightsStaleItem{},
		ReadsByFolder: []InsightsFolderReads{},
	}

	// Collect heat paths visible to caller.
	heatPaths := make([]string, 0, len(heat))
	for p, e := range heat {
		if !vis.canRead(p) {
			continue
		}
		if e.Human+e.Agent+e.Share <= 0 {
			continue
		}
		heatPaths = append(heatPaths, p)
	}
	sort.Strings(heatPaths)

	heatLive, err := s.LiveFilesBatch(ctx, project, heatPaths, vis)
	if err != nil {
		return out, err
	}

	// Home: stale_hot (top 3 across project, matching home.ts:staleHot).
	var staleAll []InsightsStaleItem
	for _, p := range heatPaths {
		fi, ok := heatLive[p]
		if !ok {
			continue
		}
		e := heat[p]
		total := e.Human + e.Agent + e.Share
		d, hasD := insightsDaysSince(fi.Time, now)
		if !hasD {
			continue
		}
		if total >= insightsHotReads && d >= insightsStaleDays {
			staleAll = append(staleAll, InsightsStaleItem{
				Path:     p,
				Reads:    total,
				Human:    e.Human,
				Agent:    e.Agent,
				Share:    e.Share,
				Days:     d,
				Time:     fi.Time,
				User:     fi.User,
				UserName: fi.UserName,
				Author:   fi.Author,
			})
		}
	}
	sort.Slice(staleAll, func(i, j int) bool {
		if staleAll[i].Reads != staleAll[j].Reads {
			return staleAll[i].Reads > staleAll[j].Reads
		}
		return staleAll[i].Path < staleAll[j].Path
	})
	if len(staleAll) > 3 {
		staleAll = staleAll[:3]
	}
	out.StaleHot = staleAll

	// Home: reads_by_folder (30d reads per top-level folder, busiest first).
	topReads := make(map[string]int64)
	for _, p := range heatPaths {
		slash := strings.IndexByte(p, '/')
		if slash <= 0 {
			continue
		}
		e := heat[p]
		topReads[p[:slash]] += e.Human + e.Agent + e.Share
	}
	if len(topReads) > 0 {
		topLatest := make(map[string]time.Time, len(topReads))
		if !vis.hides() {
			rows, err := s.r.QueryContext(ctx,
				s.q(`SELECT dir_path, latest_unix, latest_nsec FROM project_dirs WHERE project = ? AND parent_dir = ''`),
				project,
			)
			if err != nil {
				return out, err
			}
			for rows.Next() {
				var dk string
				var lu int64
				var lns int32
				if err := rows.Scan(&dk, &lu, &lns); err != nil {
					rows.Close()
					return out, err
				}
				name := strings.TrimSuffix(decodeSQLPathKey(dk), "/")
				topLatest[name] = timeFromUnixNsec(lu, lns)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return out, err
			}
			rows.Close()
		} else {
			for name := range topReads {
				var latest time.Time
				err := s.ScanLiveFilesKeyset(ctx, project, name+"/", vis, func(_ string, fi FileInfo) (bool, error) {
					if fi.Time.After(latest) {
						latest = fi.Time
					}
					return false, nil
				})
				if err != nil {
					return out, err
				}
				topLatest[name] = latest
			}
		}
		folderReads := make([]InsightsFolderReads, 0, len(topReads))
		for name, rds := range topReads {
			if rds <= 0 {
				continue
			}
			var dPtr *float64
			if t := topLatest[name]; !t.IsZero() {
				d, _ := insightsDaysSince(t, now)
				dPtr = &d
			}
			folderReads = append(folderReads, InsightsFolderReads{
				Name:  name,
				Reads: rds,
				Fresh: insightsFreshness(dPtr),
			})
		}
		sort.Slice(folderReads, func(i, j int) bool {
			if folderReads[i].Reads != folderReads[j].Reads {
				return folderReads[i].Reads > folderReads[j].Reads
			}
			return folderReads[i].Name < folderReads[j].Name
		})
		out.ReadsByFolder = folderReads
	}

	if mode == "home" {
		return out, nil
	}

	// Full Insights mode.
	cleanScope := strings.TrimSuffix(scope, "/")
	scopeIsDir := cleanScope == ""
	if cleanScope != "" {
		has, err := s.HasLivePrefix(ctx, project, cleanScope+"/", vis)
		if err != nil {
			return out, err
		}
		scopeIsDir = has
	}
	out.ScopeIsDir = &scopeIsDir

	inScope := func(p string) bool {
		if cleanScope == "" {
			return true
		}
		return p == cleanScope || strings.HasPrefix(p, cleanScope+"/")
	}

	// Read files & orphans within scope.
	readPts := make([]InsightsFilePoint, 0)
	orphans := make([]InsightsOrphanPoint, 0)
	for _, p := range heatPaths {
		if !inScope(p) {
			continue
		}
		e := heat[p]
		total := e.Human + e.Agent + e.Share
		if fi, ok := heatLive[p]; ok {
			d, _ := insightsDaysSince(fi.Time, now)
			readPts = append(readPts, InsightsFilePoint{
				Path:     p,
				Human:    e.Human,
				Agent:    e.Agent,
				Share:    e.Share,
				Total:    total,
				Days:     d,
				Time:     fi.Time,
				Size:     fi.Size,
				User:     fi.User,
				UserName: fi.UserName,
				Author:   fi.Author,
				Editor:   insightsEditor(fi),
			})
		} else {
			orphans = append(orphans, InsightsOrphanPoint{
				Path:  p,
				Human: e.Human,
				Agent: e.Agent,
				Share: e.Share,
				Total: total,
			})
		}
	}
	out.ReadFiles = &readPts
	out.Orphans = &orphans

	scopeBase := ""
	if scopeIsDir {
		scopeBase = cleanScope
	}

	type tmGroup struct {
		fileCount  int
		human      int64
		agent      int64
		share      int64
		reads      int64
		readDays   []float64
		allDays    []float64
		staleCount int
	}
	tmGroups := make(map[string]*tmGroup)
	totalFiles := 0
	var minDays, maxDays float64
	hasRange := false

	processFile := func(p string, ts time.Time) {
		totalFiles++
		d, _ := insightsDaysSince(ts, now)
		if !hasRange {
			minDays, maxDays = d, d
			hasRange = true
		} else {
			if d < minDays {
				minDays = d
			}
			if d > maxDays {
				maxDays = d
			}
		}
		k := insightsGroupKey(p, scopeBase)
		g := tmGroups[k]
		if g == nil {
			g = &tmGroup{}
			tmGroups[k] = g
		}
		g.fileCount++
		e := heat[p]
		tot := e.Human + e.Agent + e.Share
		if tot > 0 {
			g.human += e.Human
			g.agent += e.Agent
			g.share += e.Share
			g.reads += tot
			g.readDays = append(g.readDays, d)
			if tot >= insightsHotReads && d >= insightsStaleDays {
				g.staleCount++
			}
		} else if len(g.allDays) < 2000 {
			// Bounded sample for median age when a folder has zero reads.
			g.allDays = append(g.allDays, d)
		}
	}

	if !vis.hides() && cleanScope != "" && !scopeIsDir {
		if fi, ok, err := s.LiveFile(ctx, project, cleanScope); err != nil {
			return out, err
		} else if ok {
			processFile(cleanScope, fi.Time)
		}
	} else {
		var b strings.Builder
		args := []any{project}
		b.WriteString(`SELECT path, op_time, op_unix, op_nsec FROM project_files WHERE project = ? AND deleted = 0`)
		if cleanScope != "" {
			appendPathScopeSQL(&b, &args, cleanScope)
		}
		appendVisiblePathSQL(&b, &args, "path", vis)
		rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var raw, opTime string
			var ou, ons sql.NullInt64
			if err := rows.Scan(&raw, &opTime, &ou, &ons); err != nil {
				rows.Close()
				return out, err
			}
			p := decodeSQLPathKey(raw)
			if !inScope(p) || (vis.hides() && !vis.canRead(p)) {
				continue
			}
			var ts time.Time
			if ou.Valid && ons.Valid {
				ts = timeFromUnixNsec(ou.Int64, int32(ons.Int64))
			} else if opTime != "" {
				ts, _ = time.Parse(time.RFC3339Nano, opTime)
			}
			processFile(p, ts)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return out, err
		}
		rows.Close()
	}

	out.TotalFiles = &totalFiles
	if hasRange {
		out.AgeRange = &InsightsAgeRange{Min: minDays, Max: maxDays}
	}

	tmFolders := make([]InsightsTreemapFolder, 0, len(tmGroups))
	for k, g := range tmGroups {
		label := "(root)"
		if k != "" {
			if k == scopeBase {
				label = "(files here)"
			} else if scopeBase != "" {
				label = strings.TrimPrefix(k, scopeBase+"/")
			} else {
				label = k
			}
		}
		medDays := 0.0
		if len(g.readDays) > 0 {
			medDays = insightsMedianFloat(g.readDays)
		} else {
			medDays = insightsMedianFloat(g.allDays)
		}
		tmFolders = append(tmFolders, InsightsTreemapFolder{
			Key:        k,
			Label:      label,
			FileCount:  g.fileCount,
			Reads:      g.reads,
			Human:      g.human,
			Agent:      g.agent,
			Share:      g.share,
			Value:      g.reads + int64(g.fileCount),
			Days:       medDays,
			Danger:     g.staleCount > 0,
			StaleCount: g.staleCount,
		})
	}
	sort.Slice(tmFolders, func(i, j int) bool {
		if tmFolders[i].Value != tmFolders[j].Value {
			return tmFolders[i].Value > tmFolders[j].Value
		}
		return tmFolders[i].Key < tmFolders[j].Key
	})
	out.TreemapFolders = &tmFolders

	if hasDrill {
		drillFiles := make([]InsightsFilePoint, 0)
		// Narrow SQL query based on drill groupKey.
		scopeDepth := 0
		if scopeBase != "" {
			scopeDepth = len(strings.Split(scopeBase, "/"))
		}
		drillClean := strings.TrimSuffix(drill, "/")
		drillDepth := 0
		if drillClean != "" {
			drillDepth = len(strings.Split(drillClean, "/"))
		}
		var b strings.Builder
		args := []any{project}
		b.WriteString(`SELECT ` + liveFileCols + ` FROM project_files WHERE project = ? AND deleted = 0`)
		if drillClean == "" {
			b.WriteString(` AND parent_dir = ''`)
		} else if drillDepth < scopeDepth+2 {
			b.WriteString(` AND parent_dir = ?`)
			args = append(args, sqlPathKey(drillClean+"/"))
		} else {
			b.WriteString(` AND path >= ? AND path < ?`)
			args = append(args, sqlPathKey(drillClean+"/"), sqlPathKey(prefixUpper(drillClean+"/")))
		}
		appendVisiblePathSQL(&b, &args, "path", vis)
		rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			p, fi, err := scanLiveFileRow(rows)
			if err != nil {
				rows.Close()
				return out, err
			}
			if !inScope(p) || (vis.hides() && !vis.canRead(p)) {
				continue
			}
			if insightsGroupKey(p, scopeBase) != drillClean {
				continue
			}
			e := heat[p]
			total := e.Human + e.Agent + e.Share
			d, _ := insightsDaysSince(fi.Time, now)
			drillFiles = append(drillFiles, InsightsFilePoint{
				Path:     p,
				Name:     stdpath.Base(p),
				Human:    e.Human,
				Agent:    e.Agent,
				Share:    e.Share,
				Total:    total,
				Days:     d,
				Time:     fi.Time,
				Size:     fi.Size,
				User:     fi.User,
				UserName: fi.UserName,
				Author:   fi.Author,
				Editor:   insightsEditor(fi),
			})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return out, err
		}
		rows.Close()
		sort.Slice(drillFiles, func(i, j int) bool {
			if drillFiles[i].Total != drillFiles[j].Total {
				return drillFiles[i].Total > drillFiles[j].Total
			}
			return drillFiles[i].Path < drillFiles[j].Path
		})
		out.DrillFiles = &drillFiles
	}

	return out, nil
}
