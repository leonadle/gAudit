package inspect

import (
	"os"
	"path/filepath"
	"sqlSyntaxAudit/common/kv"
	"sqlSyntaxAudit/common/utils"
	"sqlSyntaxAudit/config"
	"sqlSyntaxAudit/controllers/parser"
	"sqlSyntaxAudit/forms"
	"sqlSyntaxAudit/global"
	"strings"
	"testing"

	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/stretchr/testify/require"
)

func TestCreateIndexAlterSuggestion(t *testing.T) {
	for _, tt := range []struct {
		name  string
		query string
		want  string
	}{
		{
			name:  "conditional index with qualified table and prefix length",
			query: "CREATE INDEX IF NOT EXISTS `idx_``email` ON `shop`.`Orders` (`email`(12) DESC)",
			want:  "建议改用 ALTER TABLE `shop`.`Orders` ADD INDEX IF NOT EXISTS `idx_``email`(`email`(12) DESC);",
		},
		{
			name:  "unique expression index with options",
			query: "CREATE UNIQUE INDEX uniq_name USING BTREE ON users ((lower(name))) COMMENT 'a''b\\\\c' INVISIBLE ALGORITHM=INPLACE LOCK=NONE",
			want:  "建议改用 ALTER TABLE `users` ADD UNIQUE INDEX `uniq_name`((LOWER(`name`))) USING BTREE COMMENT 'a''b\\\\c' INVISIBLE, ALGORITHM = INPLACE, LOCK = NONE;",
		},
		{
			name:  "fulltext index",
			query: "CREATE FULLTEXT INDEX full_body ON articles (body)",
			want:  "建议改用 ALTER TABLE `articles` ADD FULLTEXT `full_body`(`body`);",
		},
		{
			name:  "conditional unique index needs a general suggestion",
			query: "CREATE UNIQUE INDEX IF NOT EXISTS uniq_name ON users (name)",
			want:  "建议用 ALTER TABLE 添加索引，并保留原有的索引类型和选项，请确认目标数据库支持对应的 IF NOT EXISTS 语法",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			audit, warns, err := parser.NewParse(tt.query, "", "")
			require.NoError(t, err)
			require.Empty(t, warns)
			stmt := audit.TiStmt[0].(*ast.CreateIndexStmt)
			alter, err := indexStmtToAlter(stmt)
			require.NoError(t, err)

			suggestion := createIndexAlterSuggestion(stmt, alter)
			require.Equal(t, tt.want, suggestion)
			if sql := strings.TrimPrefix(suggestion, "建议改用 "); sql != suggestion {
				rewritten, warns, err := parser.NewParse(sql, "", "")
				require.NoError(t, err)
				require.Empty(t, warns)
				require.IsType(t, &ast.AlterTableStmt{}, rewritten.TiStmt[0])
			}
		})
	}
}

func TestIndexStmtSuggestionSetting(t *testing.T) {
	const createIndex = "CREATE INDEX idx_id ON other_db.orders (id)"
	const dropIndex = "DROP INDEX idx_id ON other_db.orders"
	const suggestAlter = "建议改用 ALTER TABLE `other_db`.`orders` ADD INDEX `idx_id`(`id`);"
	const defaultConfig = `{}`
	const disabledConfig = `{"SUGGEST_ALTER_TABLE_ADD_INDEX":false}`
	const mysqlVersion = "5.7.35-log"

	serviceConfig := global.App.AuditConfig
	t.Cleanup(func() { global.App.AuditConfig = serviceConfig })
	for _, tt := range []struct {
		name       string
		query      string
		configJSON string
		version    string
		override   map[string]interface{}
		want       []string
	}{
		{name: "enabled by default", query: createIndex, configJSON: defaultConfig, version: mysqlVersion, want: []string{suggestAlter}},
		{name: "disabled in service config", query: createIndex, configJSON: disabledConfig, version: mysqlVersion},
		{name: "enabled for one request", query: createIndex, configJSON: disabledConfig, version: mysqlVersion, override: map[string]interface{}{"SUGGEST_ALTER_TABLE_ADD_INDEX": true}, want: []string{suggestAlter}},
		{name: "disabled for one request", query: createIndex, configJSON: defaultConfig, version: mysqlVersion, override: map[string]interface{}{"SUGGEST_ALTER_TABLE_ADD_INDEX": false}},
		{name: "drop index", query: dropIndex, configJSON: defaultConfig, version: mysqlVersion},
		{name: "TiDB", query: createIndex, configJSON: defaultConfig, version: "5.7.25-TiDB-v8.1.2", override: map[string]interface{}{"SUGGEST_ALTER_TABLE_ADD_INDEX": true}},
		{name: "no version", query: createIndex, configJSON: defaultConfig},
	} {
		t.Run(tt.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "config.json")
			require.NoError(t, os.WriteFile(configPath, []byte(tt.configJSON), 0600))
			global.App.AuditConfig = config.InitializeAuditConfig(configPath)
			checker := Checker{
				Form: forms.SyntaxAuditForm{SqlText: tt.query, CustomAuditParams: tt.override},
				DB:   &utils.DB{Database: "shop"},
			}
			require.NoError(t, checker.Parse())

			cache := kv.NewKVCache(t.Name())
			cache.Put("dbVersion", tt.version)
			data, mergeAlter := checker.IndexStmt(checker.Audit.TiStmt[0], cache, "finger")
			require.Equal(t, append([]string{"不允许跨库审核[表`other_db`.`orders`]"}, tt.want...), data.Summary)
			require.Equal(t, "WARN", data.Level)
			require.Equal(t, tt.query, data.Query)
			require.Equal(t, "finger", data.FingerId)
			require.Equal(t, "other_db.orders", mergeAlter)
		})
	}
}
