package db

import (
	"fmt"
	"strings"
)

// TableStat reports the outcome of copying one table.
type TableStat struct {
	Table    string   `json:"table"`
	Inserted int      `json:"inserted"`
	Skipped  int      `json:"skipped"`           // rows already present in the destination (PK conflict)
	Dropped  []string `json:"dropped,omitempty"` // source columns not present in the destination schema
}

// copyOrder lists every table, parents before children so foreign keys
// (declared ON DELETE CASCADE) are satisfied during the copy.
var copyOrder = []string{
	"projects",
	// Project-level CLAUDE.md — a direct child of projects, so it travels
	// with them (and before any requirement-scoped table).
	"project_claude_docs",
	// …and its version history, which is a child of the same project.
	"project_claude_doc_revisions",
	"memories",
	"requirements",
	// 跨项目需求 (cross-project requirement) — the top-level entity that
	// spans several projects. Parents before children: the entity itself,
	// then its project mapping / phases / phase items.
	"cross_requirements",
	"cross_requirement_projects",
	"cross_requirement_phases",
	"cross_requirement_phase_items",
	// 基线台账 — 记录整体方案是对着哪个提交写的。It is a child of the
	// cross requirement (and of the projects it names), so it travels after
	// both.
	"cross_requirement_bases",
	// 跨项目需求的附件 — owner 是 cross_requirements 行，随它一起搬。
	"cross_requirement_attachments",
	// 跨项目需求的「方案调整对话」轮次 — 同样是 cross_requirements 的子表，
	// 随它一起搬（讨论记录丢了，「按结论重新补全方案」就没东西可依据）。
	"cross_requirement_qa_turns",
	// Dependency edges between sibling sub-requirements — both endpoints are
	// requirements, and "requirements" has already been copied above.
	"requirement_dependencies",
	"requirement_attachments",
	// Authorized directories (--add-dir grants) are requirement-scoped like
	// the attachments above, so they travel with the requirement.
	"requirement_dirs",
	"design_revisions",
	// Review sessions own their attachments — parent before child.
	"code_reviews",
	"code_review_attachments",
	"code_review_followups",
	"code_review_revisions",
	"knowledge",
	"conversations",
	"refinement_chats",
	// coding_chats was missing from the copy list even though the table has
	// existed since the analyst/developer chat transcript was introduced — a
	// database migration therefore silently dropped every requirement's
	// developer transcript. Added here alongside the QA turn table so the two
	// requirement-scoped chat tables move together.
	"coding_chats",
	"requirement_qa_turns",
	"project_run_configs",
	"platform_tokens",
	"roles",
	"settings",
	"claude_configs",
	"weekly_reports",
	"job_logs",
	"token_usage",
	// RBAC tables (parents before join tables).
	"users",
	"acl_roles",
	"permissions",
	"acl_role_permissions",
	"acl_user_roles",
	"user_projects",
	"project_stars",
	"sessions",
	"sub_tasks",
	// 子任务的思考文本与实施方案正文 —— sub_tasks 的子表，随它一起搬。
	// sub_task_thinking 此前漏登记，跨库迁移会静默丢掉所有子任务的思考文本
	// （与 coding_chats 当年的同类 bug 同型，见本文件 59-64 行注释），一并补上。
	"sub_task_thinking",
	"sub_task_plans",
	"scheduled_tasks",
	// IM channels (Slack / 飞书). Parents before children: the channel owns
	// its bindings, a binding owns its inbound messages.
	"im_channels",
	"im_bindings",
	"im_messages",
}

// Migrate copies all data from src into dst (which must already be migrated —
// Init does that). IDs are preserved verbatim. Rows that conflict with an
// existing destination row are counted as skipped, so re-running a partial
// migration is safe.
func Migrate(src, dst *DB, logf func(string)) ([]TableStat, error) {
	if src.dialect == dst.dialect && src.dialect != SQLite {
		return nil, fmt.Errorf("source and destination are both %s", src.dialect)
	}
	stats := make([]TableStat, 0, len(copyOrder))
	for _, table := range copyOrder {
		st, err := copyTable(src, dst, table)
		if err != nil {
			return stats, err
		}
		if logf != nil {
			msg := fmt.Sprintf("%-22s %d inserted, %d skipped", table, st.Inserted, st.Skipped)
			if len(st.Dropped) > 0 {
				msg += fmt.Sprintf(" (legacy columns dropped: %s)", strings.Join(st.Dropped, ", "))
			}
			logf(msg)
		}
		stats = append(stats, st)
	}
	return stats, nil
}

// tableColumns returns the column names of a table without reading rows —
// portable across all three drivers.
func tableColumns(d *DB, table string) ([]string, error) {
	rows, err := d.Query("SELECT * FROM " + table + " WHERE 1=0")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return rows.Columns()
}

func copyTable(src, dst *DB, table string) (TableStat, error) {
	st := TableStat{Table: table}

	srcCols, err := tableColumns(src, table)
	if err != nil {
		// A table added in a later release won't exist in an older source
		// database (e.g. token_usage when migrating from a pre-usage DB).
		// Skip it instead of aborting the whole migration.
		if isNoTableError(err) {
			return st, nil
		}
		return st, fmt.Errorf("read %s columns: %w", table, err)
	}
	dstCols, err := tableColumns(dst, table)
	if err != nil {
		return st, fmt.Errorf("read %s columns: %w", table, err)
	}

	// Copy only columns the destination schema knows about. Source databases
	// may carry legacy columns from removed features (e.g. ad-hoc ALTERs from
	// old branches); those are reported as dropped rather than failing.
	inDst := make(map[string]bool, len(dstCols))
	for _, c := range dstCols {
		inDst[c] = true
	}
	var cols []string
	for _, c := range srcCols {
		if inDst[c] {
			cols = append(cols, c)
		} else {
			st.Dropped = append(st.Dropped, c)
		}
	}

	srcQuoted := make([]string, len(cols))
	for i, c := range cols {
		srcQuoted[i] = src.Ident(c)
	}
	rows, err := src.Query("SELECT " + strings.Join(srcQuoted, ", ") + " FROM " + table)
	if err != nil {
		return st, fmt.Errorf("read %s: %w", table, err)
	}
	defer rows.Close()

	// Quote every identifier for the destination dialect (the `key` column is
	// reserved in MySQL), then let the DB wrapper rebind `?` as needed.
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = dst.Ident(c)
	}
	insert := fmt.Sprintf("INSERT INTO %s (%s) VALUES (?%s)",
		table, strings.Join(quoted, ", "), strings.Repeat(", ?", len(cols)-1))

	// Rows are inserted in autocommit mode (no wrapping transaction) so a
	// skippable row error doesn't poison subsequent inserts — on PostgreSQL a
	// failed statement aborts the whole transaction. One-shot migrations over
	// small tables don't need batch speed.
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return st, fmt.Errorf("scan %s: %w", table, err)
		}
		// []byte → string so text columns land as text on every driver.
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				vals[i] = string(b)
			}
		}
		if _, err := dst.Exec(insert, vals...); err != nil {
			if isSkippableRowError(err) {
				st.Skipped++
				continue
			}
			return st, fmt.Errorf("insert into %s: %w", table, err)
		}
		st.Inserted++
	}
	if err := rows.Err(); err != nil {
		return st, fmt.Errorf("read %s: %w", table, err)
	}
	return st, nil
}

// isNoTableError reports whether err is a "table does not exist" error from
// the source driver. The migration source is always SQLite, so we only match
// SQLite's "no such table" spelling; this lets copyTable skip tables that were
// added in a release newer than the source database.
func isNoTableError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "no such table")
}

// isSkippableRowError reports whether a row-level insert error is safe to
// skip during a one-shot copy: duplicates (re-running a partial migration)
// and FK violations (orphaned rows — SQLite doesn't enforce FKs by default,
// so old databases accumulate them; strict targets reject the insert).
func isSkippableRowError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate entry") || // MySQL 1062
		strings.Contains(msg, "duplicate key") || // Postgres 23505
		strings.Contains(msg, "unique constraint") || // SQLite
		strings.Contains(msg, "foreign key constraint") // MySQL 1452 / Postgres 23503
}
