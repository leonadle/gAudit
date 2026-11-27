package inspect

import (
	"fmt"
	"strings"
	"testing"

	"sqlSyntaxAudit/forms"
	"sqlSyntaxAudit/global"

	"github.com/stretchr/testify/require"
)

func TestUniqueIndexMigration(t *testing.T) {
	table := "uk_test_" + GetRandomString2(8)
	db := global.App.DB
	require.NoError(t, db.Exec("CREATE TABLE "+table+" (id INT PRIMARY KEY, label VARCHAR(16), tenant INT, code CHAR(10), UNIQUE KEY uk_code (code)) CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci").Error)
	t.Cleanup(func() { require.NoError(t, db.Exec("DROP TABLE "+table).Error) })

	var values []string
	for id := 1; id <= 48; id++ {
		values = append(values, fmt.Sprintf("(%d, 'label%d', NULL, NULL)", id, id))
	}
	require.NoError(t, db.Exec("INSERT INTO "+table+" (id,label,tenant,code) VALUES "+strings.Join(values, ",")).Error)

	audit := func(t *testing.T, query string) ReturnData {
		t.Helper()
		checker := Checker{Form: forms.SyntaxAuditForm{
			DbUser: DbUser, DbPassword: DbPassword, DbHost: DbHost, DbPort: DbPort, DB: DB, Timeout: 3000,
			SqlText: strings.ReplaceAll(query, "{table}", table),
			CustomAuditParams: map[string]interface{}{
				"ENABLE_COLUMN_NOT_NULL": false, "CHECK_COLUMN_COMMENT": false, "CHECK_UNIQ_INDEX_PREFIX": false,
				"ENABLE_REDUNDANT_INDEX": true, "SUGGEST_ALTER_TABLE_ADD_INDEX": false,
			},
		}}
		err, data := checker.Check(t.Name())
		require.NoError(t, err)
		require.Len(t, data, 1)
		return data[0]
	}
	for _, tc := range []struct{ name, query, warning string }{
		{"incident", "ALTER TABLE {table} ADD settlement_number CHAR(10) NOT NULL DEFAULT '' COMMENT '結算單號' AFTER id, ADD UNIQUE KEY uk_settlement_number (settlement_number)", "相同的非 NULL 键值"},
		{"nullable constant inline", "ALTER TABLE {table} ADD n INT NULL DEFAULT 0 UNIQUE", "相同的非 NULL 键值"},
		{"reverse order", "ALTER TABLE {table} ADD UNIQUE KEY uk (N), ADD n INT DEFAULT 5", "相同的非 NULL 键值"},
		{"changing new default again", "ALTER TABLE {table} ADD n INT DEFAULT NULL, ALTER COLUMN n SET DEFAULT 0, ADD UNIQUE KEY uk (n)", "无法按目标列或表达式确认唯一性"},
		{"all new constant parts", "ALTER TABLE {table} ADD (n INT DEFAULT 0, a INT DEFAULT 1), ADD UNIQUE KEY uk (n,a)", "相同的非 NULL 键值"},
		{"one new null part", "ALTER TABLE {table} ADD (n INT DEFAULT 0, a INT DEFAULT NULL), ADD UNIQUE KEY uk (n,a)", ""},
		{"no explicit default", "ALTER TABLE {table} ADD n INT NOT NULL UNIQUE", "相同的非 NULL 键值"},
		{"safe staged add", "ALTER TABLE {table} ADD settlement_number CHAR(10) DEFAULT NULL, ADD UNIQUE KEY uk_settlement_number (settlement_number)", ""},
		{"constant plus distinct existing column", "ALTER TABLE {table} ADD n INT DEFAULT 0, ADD UNIQUE KEY uk (n, id)", ""},
		{"constant plus duplicate existing prefix", "ALTER TABLE {table} ADD n INT DEFAULT 0, ADD UNIQUE KEY uk (n, label(3))", "存量数据存在重复键值"},
		{"multiple nulls", "ALTER TABLE {table} ADD UNIQUE KEY uk (tenant, label(2))", ""},
		{"conditional add uses existing data", "ALTER TABLE {table} ADD COLUMN IF NOT EXISTS label VARCHAR(16) DEFAULT NULL, ADD UNIQUE KEY uk (label(2))", "存量数据存在重复键值"},
		{"existing distinct values", "CREATE UNIQUE INDEX uk ON {table} (label)", ""},
		{"existing conflicting prefix", "CREATE UNIQUE INDEX uk ON {table} (label(2))", "存量数据存在重复键值"},
		{"data read failure", "ALTER TABLE {table} ADD UNIQUE KEY uk (unknown_col)", "检查失败"},
		{"nullable to required before backfill", "ALTER TABLE {table} MODIFY code CHAR(10) NOT NULL", "仍有 NULL"},
		{"invalid explicit null", "ALTER TABLE {table} ADD n INT NOT NULL DEFAULT NULL UNIQUE", "不能定义"},
		{"default still required on ordinary columns", "ALTER TABLE {table} MODIFY label VARCHAR(16) NOT NULL", "需要设置一个默认值"},
		{"dropping only unique index", "ALTER TABLE {table} DROP INDEX uk_code, MODIFY code CHAR(10) NOT NULL", "需要设置一个默认值"},
		{"existing expression", "CREATE UNIQUE INDEX uk ON {table} ((UPPER(label)))", ""},
		{"unique expression requires verification", "CREATE UNIQUE INDEX uk ON {table} ((LENGTH(label)))", "无法按目标列或表达式确认唯一性"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := audit(t, tc.query)
			if tc.warning == "" {
				require.Equal(t, "INFO", got.Level, got.Summary)
				return
			}
			require.Equal(t, "WARN", got.Level)
			require.Contains(t, strings.Join(got.Summary, " "), tc.warning)
		})
	}

	require.NoError(t, db.Exec("ALTER TABLE "+table+" ADD settlement_number CHAR(10) NULL DEFAULT NULL, ADD UNIQUE KEY uk_settlement_number (settlement_number)").Error)
	require.NoError(t, db.Exec("UPDATE "+table+" SET settlement_number = LPAD(id, 10, '0'), code = LPAD(id, 10, '0')").Error)
	tighten := "ALTER TABLE {table} MODIFY settlement_number CHAR(10) NOT NULL"
	result := audit(t, tighten)
	require.Equal(t, "INFO", result.Level, result.Summary)
	require.NoError(t, db.Exec(strings.ReplaceAll(tighten, "{table}", table)).Error)
	var distinctNumbers int
	require.NoError(t, db.Raw("SELECT COUNT(DISTINCT settlement_number) FROM "+table).Scan(&distinctNumbers).Error)
	require.Equal(t, 48, distinctNumbers)
	got := audit(t, "ALTER TABLE {table} MODIFY code CHAR(10) NOT NULL")
	require.Equal(t, "INFO", got.Level, got.Summary)

	require.NoError(t, db.Exec("UPDATE "+table+" SET label = 'LABEL2' WHERE id = 1").Error)
	got = audit(t, "ALTER TABLE {table} ADD UNIQUE KEY uk (label)")
	require.Contains(t, strings.Join(got.Summary, " "), "存量数据存在重复键值")
}
