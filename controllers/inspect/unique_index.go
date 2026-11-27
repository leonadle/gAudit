package inspect

import (
	"fmt"
	"strings"

	"sqlSyntaxAudit/common/utils"
	"sqlSyntaxAudit/config"
	"sqlSyntaxAudit/controllers/process"

	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/pingcap/tidb/pkg/parser/mysql"
)

// Keep column-level UNIQUE and table-level UNIQUE on the same audit path.
func uniqueIndexes(cols []*ast.ColumnDef, constraints []*ast.Constraint) []*ast.Constraint {
	var indexes []*ast.Constraint
	for _, key := range constraints {
		switch key.Tp {
		case ast.ConstraintUniq, ast.ConstraintUniqKey, ast.ConstraintUniqIndex:
			indexes = append(indexes, key)
		}
	}
	for _, col := range cols {
		if hasColumnOption(col, ast.ColumnOptionUniqKey) {
			indexes = append(indexes, &ast.Constraint{
				Name: col.Name.Name.O, Tp: ast.ConstraintUniq,
				Keys: []*ast.IndexPartSpecification{{Column: col.Name}},
			})
		}
	}
	return indexes
}

func hasColumnOption(col *ast.ColumnDef, kind ast.ColumnOptionType) bool {
	for _, opt := range col.Options {
		if opt.Tp == kind {
			return true
		}
	}
	return false
}

func addedUniqueIndexes(stmt *ast.AlterTableStmt) []*ast.Constraint {
	var indexes []*ast.Constraint
	for _, spec := range stmt.Specs {
		switch spec.Tp {
		case ast.AlterTableAddColumns, ast.AlterTableModifyColumn, ast.AlterTableChangeColumn:
			indexes = append(indexes, uniqueIndexes(spec.NewColumns, spec.NewConstraints)...)
		case ast.AlterTableAddConstraint:
			indexes = append(indexes, uniqueIndexes(nil, []*ast.Constraint{spec.Constraint})...)
		}
	}
	return indexes
}

func singleUniqueColumns(indexes []*ast.Constraint) map[string]bool {
	cols := make(map[string]bool)
	for _, index := range indexes {
		if len(index.Keys) == 1 && index.Keys[0].Column != nil {
			cols[index.Keys[0].Column.Name.L] = true
		}
	}
	return cols
}

func uniqueIndexName(key *ast.Constraint) string {
	if key.Name == "" && len(key.Keys) > 0 && key.Keys[0].Column != nil {
		return key.Keys[0].Column.Name.O
	}
	return key.Name
}

// Resolve existing single-column keys against the target column and index names.
func uniqueColumnsAfterAlter(stmt *ast.AlterTableStmt, source *ast.CreateTableStmt) map[string]bool {
	cols := singleUniqueColumns(effectiveAddedKeys(stmt, source, addedUniqueIndexes(stmt)))
	dropped := make(map[string]bool)
	renamed := make(map[string]string)
	for _, spec := range stmt.Specs {
		switch spec.Tp {
		case ast.AlterTableDropIndex:
			dropped[strings.ToLower(spec.Name)] = true
		case ast.AlterTableDropColumn:
			renamed[spec.OldColumnName.Name.L] = ""
		case ast.AlterTableChangeColumn:
			renamed[spec.OldColumnName.Name.L] = spec.NewColumns[0].Name.Name.L
		case ast.AlterTableRenameColumn:
			renamed[spec.OldColumnName.Name.L] = spec.NewColumnName.Name.L
		}
	}
	for _, key := range uniqueIndexes(source.Cols, source.Constraints) {
		if dropped[strings.ToLower(uniqueIndexName(key))] || len(key.Keys) != 1 || key.Keys[0].Column == nil {
			continue
		}
		name := key.Keys[0].Column.Name.L
		if newName, ok := renamed[name]; ok {
			name = newName
		}
		if name != "" {
			cols[name] = true
		}
	}
	return cols
}

// For the second migration step, allow the writer to supply a required unique
// value. Check for NULLs before gh-ost copies into the tightened column.
func (r *Rule) checkRequiredUniqueColumns(stmt *ast.AlterTableStmt, source *ast.CreateTableStmt, cols []process.ColOptions) {
	if stmt == nil {
		return
	}
	unique := uniqueColumnsAfterAlter(stmt, source)
	table := utils.QuoteTableName(tableNameWithSchema(stmt.Table))
	nullable := make(map[string]bool)
	for _, col := range source.Cols {
		nullable[col.Name.Name.L] = !hasColumnOption(col, ast.ColumnOptionNotNull)
	}
	for i := range cols {
		col := &cols[i]
		col.SingleColumnUnique = unique[strings.ToLower(col.Column)]
		oldName := col.Column
		if col.OldColumn != "" {
			oldName = col.OldColumn
		}
		if !col.SingleColumnUnique || !col.NotNullFlag || !nullable[strings.ToLower(oldName)] {
			continue
		}
		name := utils.QuoteIdentifier(oldName)
		found, err := r.hasMatchingRow("SELECT 1 FROM " + table + " WHERE " + name + " IS NULL LIMIT 1")
		if err != nil {
			r.Summary = append(r.Summary, fmt.Sprintf("表%s的列%s存量 NULL 检查失败：%s", table, name, err))
		} else if found {
			r.Summary = append(r.Summary, fmt.Sprintf("表%s的唯一索引列%s仍有 NULL，请回填后再改为 NOT NULL", table, name))
		}
	}
}

// The copy omits newly added columns. NULL and AUTO_INCREMENT cannot create
// a duplicate by themselves. Non-literal defaults need separate verification.
type copiedValue int

const (
	existingValue copiedValue = iota
	constantValue
	nullOrAutoIncrement
	unverifiedValue
)

func newColumnCopyValue(col *ast.ColumnDef) copiedValue {
	var notNull, explicitNull bool
	for _, opt := range col.Options {
		switch opt.Tp {
		case ast.ColumnOptionAutoIncrement:
			return nullOrAutoIncrement
		case ast.ColumnOptionGenerated, ast.ColumnOptionAutoRandom:
			return unverifiedValue
		case ast.ColumnOptionDefaultValue:
			expr := opt.Expr
			for {
				switch val := expr.(type) {
				case *ast.ParenthesesExpr:
					expr = val.Expr
				case ast.ValueExpr:
					if val.GetValue() == nil {
						return nullOrAutoIncrement
					}
					return constantValue
				default:
					return unverifiedValue
				}
			}
		case ast.ColumnOptionNotNull:
			notNull = true
		case ast.ColumnOptionNull:
			explicitNull = true
		}
	}
	if notNull {
		return constantValue
	}
	if col.Tp.GetType() == mysql.TypeTimestamp && !explicitNull {
		return unverifiedValue // Legacy TIMESTAMP defaults depend on server settings.
	}
	return nullOrAutoIncrement
}

func (r *Rule) RuleAlterUniqueIndexData(node *ast.StmtNode) {
	stmt := (*node).(*ast.AlterTableStmt)
	keys := addedUniqueIndexes(stmt)
	if len(keys) == 0 {
		return
	}
	table := tableNameWithSchema(stmt.Table)
	audit, err := ShowCreateTable(table, r.DB, r.KV, r.AuditConfig)
	if err != nil {
		r.Summary = append(r.Summary, err.Error())
		return
	}
	source, ok := audit.(*config.Audit).TiStmt[0].(*ast.CreateTableStmt)
	if !ok {
		r.Summary = append(r.Summary, fmt.Sprintf("无法取得表%s的列和索引定义", utils.QuoteTableName(table)))
		return
	}
	// A conditional ADD of a column that already exists takes its stored values.
	values := make(map[string]copiedValue)
	for _, col := range source.Cols {
		values[col.Name.Name.L] = existingValue
	}
	convertCharset := false
	for _, spec := range stmt.Specs {
		switch spec.Tp {
		case ast.AlterTableAddColumns:
			for _, col := range spec.NewColumns {
				name := col.Name.Name.L
				if _, exists := values[name]; !exists {
					values[name] = newColumnCopyValue(col)
				} else if !spec.IfNotExists {
					values[name] = unverifiedValue
				}
			}
		case ast.AlterTableAlterColumn:
			for _, col := range spec.NewColumns {
				if value, known := values[col.Name.Name.L]; !known || value != existingValue {
					values[col.Name.Name.L] = unverifiedValue
				}
			}
		case ast.AlterTableModifyColumn, ast.AlterTableChangeColumn:
			for _, col := range spec.NewColumns {
				values[col.Name.Name.L] = unverifiedValue
			}
		case ast.AlterTableRenameColumn:
			values[spec.NewColumnName.Name.L] = unverifiedValue
		case ast.AlterTableOption:
			for _, opt := range spec.Options {
				if opt.Tp == ast.TableOptionCharset && opt.UintValue == ast.TableOptionCharsetWithConvertTo {
					convertCharset = true
				}
			}
		}
	}

	for _, key := range effectiveAddedKeys(stmt, source, keys) {
		query, err := duplicateKeyQuery(table, key, values, convertCharset)
		if err == nil && query != "" {
			found, queryErr := r.hasMatchingRow(query)
			switch {
			case queryErr != nil:
				err = fmt.Errorf("存量重复值检查失败：%w", queryErr)
			case found:
				err = fmt.Errorf("存量数据存在重复键值，请先清理重复值再提交")
			}
		}
		if err != nil {
			r.Summary = append(r.Summary, fmt.Sprintf("表%s的唯一索引%s审核未通过：%s",
				utils.QuoteTableName(table), utils.QuoteIdentifier(uniqueIndexName(key)), err))
		}
	}
}

// An isolated IF NOT EXISTS is a no-op when the name already belongs to an
// index, including a non-unique index. Other ALTER clauses can free that name.
func effectiveAddedKeys(stmt *ast.AlterTableStmt, source *ast.CreateTableStmt, keys []*ast.Constraint) []*ast.Constraint {
	if len(stmt.Specs) == 1 && len(keys) == 1 && keys[0].IfNotExists {
		for _, index := range source.Constraints {
			switch index.Tp {
			case ast.ConstraintKey, ast.ConstraintIndex, ast.ConstraintUniq, ast.ConstraintUniqKey, ast.ConstraintUniqIndex, ast.ConstraintFulltext:
				if strings.EqualFold(index.Name, uniqueIndexName(keys[0])) {
					return nil
				}
			}
		}
	}
	return keys
}

// Generate SQL only from known index operations and quoted identifiers. Never
// send an arbitrary expression from an audit request to the target server.
func comparableKeyPart(part *ast.IndexPartSpecification) (name *ast.ColumnName, expression string) {
	if part.Column != nil {
		expression = utils.QuoteIdentifier(part.Column.Name.O)
		if part.Length > 0 {
			expression = fmt.Sprintf("LEFT(%s, %d)", expression, part.Length)
		}
		return part.Column, expression
	}
	fn, ok := part.Expr.(*ast.FuncCallExpr)
	if !ok || fn.Schema.O != "" || len(fn.Args) != 1 {
		return nil, ""
	}
	col, ok := fn.Args[0].(*ast.ColumnNameExpr)
	if !ok || col.Name.Schema.O != "" || col.Name.Table.O != "" {
		return nil, ""
	}
	switch fn.FnName.L {
	case "lower", "upper":
		return col.Name, strings.ToUpper(fn.FnName.L) + "(" + utils.QuoteIdentifier(col.Name.Name.O) + ")"
	}
	return nil, ""
}

// Project only existing, comparable key parts. A constant part cannot separate
// two rows. MySQL does not compare keys with a NULL in any part.
func duplicateKeyQuery(table string, key *ast.Constraint, values map[string]copiedValue, convertCharset bool) (string, error) {
	var groups, nonNull []string
	var unverified bool
	for _, part := range key.Keys {
		name, expression := comparableKeyPart(part)
		if name == nil {
			unverified = true
			continue
		}
		switch values[name.Name.L] {
		case nullOrAutoIncrement:
			return "", nil
		case constantValue:
			continue
		case unverifiedValue:
			unverified = true
			continue
		}
		if convertCharset {
			unverified = true
			continue
		}
		nonNull = append(nonNull, utils.QuoteIdentifier(name.Name.O)+" IS NOT NULL")
		groups = append(groups, expression)
	}
	if unverified {
		return "", fmt.Errorf("无法按目标列或表达式确认唯一性，请先完成列变更或单独核验目标索引值")
	}
	if len(groups) == 0 {
		return "", fmt.Errorf("新增列使历史行取得相同的非 NULL 键值，gh-ost 复制时可能跳过重复行。请先用 DEFAULT NULL 过渡并回填唯一值")
	}
	return fmt.Sprintf("SELECT 1 FROM %s WHERE %s GROUP BY %s HAVING COUNT(*) > 1 LIMIT 1",
		utils.QuoteTableName(table), strings.Join(nonNull, " AND "), strings.Join(groups, ", ")), nil
}

func (r *Rule) hasMatchingRow(query string) (bool, error) {
	if r.DB.Timeout > 0 {
		query = strings.Replace(query, "SELECT ", fmt.Sprintf("SELECT /*+ MAX_EXECUTION_TIME(%d) */ ", int64(r.DB.Timeout)), 1)
	}
	rows, err := r.DB.Query(query)
	if err != nil {
		return false, err
	}
	return len(*rows) > 0, nil
}
