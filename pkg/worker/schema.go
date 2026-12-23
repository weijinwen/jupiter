package worker

import (
	"fmt"
	"slices"
	"strings"
)

// MigrateTaskStore 在已初始化的 GORM 数据源创建或升级 Worker 表，供独立部署命令调用。
func MigrateTaskStore(name, tablePrefix string) error {
	_, err := newTaskStore(name, tablePrefix)
	return err
}

// MigrateTaskStore 使用调度器配置的数据源、表前缀和 schema 显式创建或升级 Worker 表。
func (c *SchedulerConfig) MigrateTaskStore() error {
	_, err := openTaskStore(c.Store, c.TablePrefix, "auto", c.Schema)
	return err
}

func (c *SchedulerConfig) validateSchemaMode() error {
	switch c.SchemaMode {
	case "", "auto", "validate", "manual":
		return nil
	default:
		return fmt.Errorf("invalid schemaMode: %q", c.SchemaMode)
	}
}

// validateSchema 只读检查调度所需的列和冲突键。不依赖外部迁移使用的索引名。
func (t *taskStore) validateSchema() error {
	for _, spec := range []struct{ table, columns, key string }{
		{t.logTable, "id run_id instance_id hostname task status trigger_type start_at end_at duration_ms error output create_at output_truncated heartbeat_at retry_count progress stop_requested session_id retry_of retry_of_id", "id"},
		{t.stateTable, "id task enabled spec concurrent distributed timeout_ns display_name description task_group update_at", "task"},
		{t.leaseTable, "task owner_id expires_at last_slot last_start", "task"},
		{t.instanceTable, "session_id instance_id hostname started_at heartbeat_at stopped_at", "session_id"},
		{t.changeTable, "id task action source actor peer instance_id session_id changed_at before_json after_json", "id"},
	} {
		rows, err := t.db.Raw("SELECT * FROM " + t.quote(spec.table) + " WHERE 1=0").Rows()
		if err != nil {
			return fmt.Errorf("validate worker table %s: %w", spec.table, err)
		}
		columns, err := rows.Columns()
		rows.Close()
		if err != nil {
			return fmt.Errorf("validate worker table %s: %w", spec.table, err)
		}
		for _, col := range strings.Fields(spec.columns) {
			if !slices.Contains(columns, col) {
				return fmt.Errorf("missing worker column %s.%s", spec.table, col)
			}
		}
		if err := t.validateUniqueKey(spec.table, spec.key); err != nil {
			return err
		}
	}
	return nil
}

// 多列或部分唯一索引不能保证同一任务只有一行状态或租约。
func (t *taskStore) validateUniqueKey(table, key string) error {
	var query string
	args := []any{table, key}
	switch t.db.Dialector.Name() {
	case "sqlite":
		query = `SELECT EXISTS (
 SELECT 1 FROM pragma_table_info(?) WHERE pk>0 GROUP BY 1 HAVING COUNT(*)=1 AND MAX(name)=?
 UNION ALL SELECT 1 FROM pragma_index_list(?) i JOIN pragma_index_info(i.name) c
 WHERE i."unique"=1 AND i.partial=0 GROUP BY i.name HAVING COUNT(*)=1 AND MAX(c.name)=?)`
		args = append(args, table, key)
	case "mysql":
		query = `SELECT EXISTS (SELECT 1 FROM information_schema.statistics
 WHERE table_schema=DATABASE() AND table_name=? AND non_unique=0
 GROUP BY index_name HAVING COUNT(*)=1 AND MAX(column_name)=? AND MAX(sub_part) IS NULL)`
	case "postgres":
		query = `SELECT EXISTS (SELECT 1 FROM pg_index i JOIN pg_attribute a
 ON a.attrelid=i.indrelid AND a.attnum=i.indkey[0]
 WHERE i.indrelid=to_regclass(?) AND a.attname=? AND i.indisunique AND i.indisvalid
 AND i.indimmediate AND i.indnatts=1 AND i.indpred IS NULL)`
		args[0] = t.quote(table)
	default:
		return fmt.Errorf("unsupported worker dialect %q", t.db.Dialector.Name())
	}
	var found bool
	if err := t.db.Raw(query, args...).Row().Scan(&found); err != nil {
		return fmt.Errorf("validate worker key %s.%s: %w", table, key, err)
	}
	if !found {
		return fmt.Errorf("missing unique key on %s.%s", table, key)
	}
	return nil
}
