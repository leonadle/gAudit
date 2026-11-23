package inspect

import (
	"fmt"
	"sqlSyntaxAudit/common/kv"
	"strings"

	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/pingcap/tidb/pkg/parser/format"
)

// IndexStmt adapts standalone CREATE/DROP INDEX statements to the existing
// ALTER TABLE index audit rules while preserving the original SQL in output.
func (c *Checker) IndexStmt(stmt ast.StmtNode, kv *kv.KVCache, fingerID string) (ReturnData, string) {
	originalSQL := stmt.Text()
	alterStmt, err := indexStmtToAlter(stmt)
	if err != nil {
		return ReturnData{
			FingerId: fingerID,
			Query:    originalSQL,
			Type:     "DDL",
			Level:    "WARN",
			Summary:  []string{err.Error()},
		}, ""
	}
	var synthetic ast.StmtNode = alterStmt
	data, mergeAlter := c.AlterTableStmt(synthetic, kv, fingerID)
	data.Query = originalSQL
	if createStmt, ok := stmt.(*ast.CreateIndexStmt); ok && c.AuditConfig.SUGGEST_ALTER_TABLE_ADD_INDEX && isMySQLSuggestionTarget(kv) {
		data.Level = "WARN"
		data.Summary = append(data.Summary, createIndexAlterSuggestion(createStmt, alterStmt))
	}
	return data, mergeAlter
}

func createIndexAlterSuggestion(stmt *ast.CreateIndexStmt, alter *ast.AlterTableStmt) string {
	const hint = "建议用 ALTER TABLE 添加索引，并保留原有的索引类型和选项"
	// The parser only supports ADD INDEX IF NOT EXISTS for ordinary indexes.
	if stmt.IfNotExists && stmt.KeyType != ast.IndexKeyTypeNone {
		return hint + "，请确认目标数据库支持对应的 IF NOT EXISTS 语法"
	}
	if stmt.IndexName == "" {
		return hint
	}

	var restored strings.Builder
	ctx := format.NewRestoreCtx(format.DefaultRestoreFlags|format.RestoreStringEscapeBackslash, &restored)
	if err := alter.Restore(ctx); err != nil {
		return hint
	}
	sql := strings.TrimSpace(restored.String())
	if opts := stmt.LockAlg; opts != nil {
		if opts.AlgorithmTp != ast.AlgorithmTypeDefault {
			sql += ", ALGORITHM = " + opts.AlgorithmTp.String()
		}
		if opts.LockTp != ast.LockTypeDefault {
			sql += ", LOCK = " + opts.LockTp.String()
		}
	}
	return "建议改用 " + sql + ";"
}

func indexStmtToAlter(stmt ast.StmtNode) (*ast.AlterTableStmt, error) {
	switch indexStmt := stmt.(type) {
	case *ast.CreateIndexStmt:
		constraintType := ast.ConstraintIndex
		switch indexStmt.KeyType {
		case ast.IndexKeyTypeNone:
		case ast.IndexKeyTypeUnique:
			constraintType = ast.ConstraintUniqIndex
		case ast.IndexKeyTypeFullText:
			constraintType = ast.ConstraintFulltext
		case ast.IndexKeyTypeSpatial:
			return nil, fmt.Errorf("TiDB不支持SPATIAL索引`%s`", indexStmt.IndexName)
		}
		return &ast.AlterTableStmt{
			Table: indexStmt.Table,
			Specs: []*ast.AlterTableSpec{{
				Tp: ast.AlterTableAddConstraint,
				Constraint: &ast.Constraint{
					IfNotExists: indexStmt.IfNotExists,
					Tp:          constraintType,
					Name:        indexStmt.IndexName,
					Keys:        indexStmt.IndexPartSpecifications,
					Option:      indexStmt.IndexOption,
				},
			}},
		}, nil
	case *ast.DropIndexStmt:
		return &ast.AlterTableStmt{
			Table: indexStmt.Table,
			Specs: []*ast.AlterTableSpec{{
				Tp:       ast.AlterTableDropIndex,
				Name:     indexStmt.IndexName,
				IfExists: indexStmt.IfExists,
			}},
		}, nil
	default:
		return nil, fmt.Errorf("不支持的索引语句类型%T", stmt)
	}
}
