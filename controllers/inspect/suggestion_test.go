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
	"testing"

	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/stretchr/testify/require"
)

func TestRenameTableSuggestion(t *testing.T) {
	for _, tt := range []struct {
		query string
		want  string
	}{
		{
			query: "ALTER TABLE old_table RENAME TO new_table;",
			want:  "RENAME TABLE `old_table` TO `new_table`;",
		},
		{
			query: "ALTER TABLE `Shop`.`Old.Table` RENAME AS `Archive`.`New``Table`",
			want:  "RENAME TABLE `Shop`.`Old.Table` TO `Archive`.`New``Table`;",
		},
		{
			query: "ALTER TABLE shop.old_table RENAME new_table",
			want:  "RENAME TABLE `shop`.`old_table` TO `new_table`;",
		},
		{query: "ALTER TABLE old_table RENAME TO new_table, ADD COLUMN id INT"},
		{query: "ALTER TABLE old_table RENAME TO new_table, LOCK=EXCLUSIVE"},
		{query: "ALTER TABLE old_table RENAME COLUMN old_col TO new_col"},
		{query: "ALTER TABLE old_table RENAME INDEX old_idx TO new_idx"},
		{query: "RENAME TABLE old_table TO new_table"},
	} {
		t.Run(tt.query, func(t *testing.T) {
			audit, warns, err := parser.NewParse(tt.query, "", "")
			require.NoError(t, err)
			require.Empty(t, warns)

			suggestion := renameTableSuggestion(audit.TiStmt[0])
			if tt.want == "" {
				require.Empty(t, suggestion)
				return
			}
			require.Equal(t, "普通表改名时，建议改用 "+tt.want, suggestion)
			rewritten, warns, err := parser.NewParse(tt.want, "", "")
			require.NoError(t, err)
			require.Empty(t, warns)
			require.IsType(t, &ast.RenameTableStmt{}, rewritten.TiStmt[0])
		})
	}
}

func TestRenameTableSuggestionSetting(t *testing.T) {
	const query = "ALTER TABLE other_db.old_table RENAME TO other_db.new_table"
	const suggestion = "普通表改名时，建议改用 RENAME TABLE `other_db`.`old_table` TO `other_db`.`new_table`;"
	const defaultConfig = `{}`
	const disabledConfig = `{"SUGGEST_RENAME_TABLE":false}`
	const mysqlVersion = "8.0.36"

	serviceConfig := global.App.AuditConfig
	t.Cleanup(func() { global.App.AuditConfig = serviceConfig })
	for _, tt := range []struct {
		name           string
		configJSON     string
		version        string
		versionComment string
		override       map[string]interface{}
		want           []string
	}{
		{name: "enabled by default", configJSON: defaultConfig, version: mysqlVersion, want: []string{suggestion}},
		{name: "disabled in service config", configJSON: disabledConfig, version: mysqlVersion},
		{name: "disabled for one request", configJSON: defaultConfig, version: mysqlVersion, override: map[string]interface{}{"SUGGEST_RENAME_TABLE": false}},
		{name: "enabled for one request", configJSON: disabledConfig, version: mysqlVersion, override: map[string]interface{}{"SUGGEST_RENAME_TABLE": true}, want: []string{suggestion}},
		{name: "TiDB", configJSON: defaultConfig, version: "8.0.11-TiDB-v8.1.2"},
		{
			name:           "TiDB with custom version",
			configJSON:     defaultConfig,
			version:        mysqlVersion,
			versionComment: "TiDB Server (Apache License 2.0) Community Edition, MySQL 5.7 compatible",
			override:       map[string]interface{}{"SUGGEST_RENAME_TABLE": true},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "config.json")
			require.NoError(t, os.WriteFile(configPath, []byte(tt.configJSON), 0600))
			global.App.AuditConfig = config.InitializeAuditConfig(configPath)
			checker := Checker{
				Form: forms.SyntaxAuditForm{SqlText: query, CustomAuditParams: tt.override},
				DB:   &utils.DB{Database: "shop"},
			}
			require.NoError(t, checker.Parse())

			cache := kv.NewKVCache(t.Name())
			cache.Put("dbVersion", tt.version)
			cache.Put("dbVersionComment", tt.versionComment)
			data, mergeAlter := checker.AlterTableStmt(checker.Audit.TiStmt[0], cache, "finger")
			require.Equal(t, append([]string{"不允许跨库审核[表`other_db`.`old_table`]"}, tt.want...), data.Summary)
			require.Equal(t, "WARN", data.Level)
			require.Equal(t, query, data.Query)
			require.Equal(t, "other_db.old_table", mergeAlter)
		})
	}
}
