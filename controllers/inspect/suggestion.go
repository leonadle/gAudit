/*
@Time    :   2022/06/30 12:04:06
@Author  :   zongfei.fu
@Desc    :   None
*/
package inspect

import (
	"sqlSyntaxAudit/common/kv"
	"sqlSyntaxAudit/controllers/process"
	"strings"

	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/pingcap/tidb/pkg/parser/format"
)

type Suggestion struct {
	AffectedRows int64 `json:"affected_rows"` // 影响行数
}

func isMySQLSuggestionTarget(cache *kv.KVCache) bool {
	version, _ := cache.Get("dbVersion").(string)
	if strings.TrimSpace(version) == "" {
		return false
	}
	comment, _ := cache.Get("dbVersionComment").(string)
	// The supported targets are MySQL and TiDB. TiDB can customize its version string.
	server := process.DbVersion{Version: version + " " + comment}
	return !server.IsTiDB()
}

func renameTableSuggestion(stmt ast.StmtNode) string {
	alter, ok := stmt.(*ast.AlterTableStmt)
	if !ok || len(alter.Specs) != 1 || alter.Specs[0].Tp != ast.AlterTableRenameTable {
		return ""
	}

	rename := &ast.RenameTableStmt{
		TableToTables: []*ast.TableToTable{{OldTable: alter.Table, NewTable: alter.Specs[0].NewTable}},
	}
	var sql strings.Builder
	if err := rename.Restore(format.NewRestoreCtx(format.DefaultRestoreFlags, &sql)); err != nil {
		return ""
	}
	return "普通表改名时，建议改用 " + sql.String() + ";"
}
