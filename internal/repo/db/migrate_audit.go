package db

import "fmt"

// verifyAuditWriteKey is read-only. A migration interrupted between adding
// the column and building its index must not start a writer unable to dedup
// ambiguous commits. A same-named non-unique or partial index is insufficient.
// Historical records and older application builds must still allow NULL.
func verifyAuditWriteKey() error {
	const name = "uidx_audit_logs_write_key"
	var query string
	switch DB.Name() {
	case "sqlite":
		query = `SELECT COUNT(*) FROM pragma_index_list('audit_logs') i
      JOIN pragma_index_info(i.name) k ON k.name = 'write_key'
      JOIN pragma_table_info('audit_logs') c ON c.name = k.name
      WHERE i.name = ? AND i."unique" = 1 AND i.partial = 0 AND c."notnull" = 0
      AND (SELECT COUNT(*) FROM pragma_index_info(i.name)) = 1`
	case "mysql":
		query = `SELECT COUNT(*) FROM information_schema.statistics i
      JOIN information_schema.columns c ON c.table_schema=i.table_schema
        AND c.table_name=i.table_name AND c.column_name=i.column_name
      WHERE i.table_schema=DATABASE() AND i.table_name='audit_logs'
        AND i.index_name=? AND i.non_unique=0 AND i.column_name='write_key'
        AND i.sub_part IS NULL AND c.is_nullable='YES' AND c.character_maximum_length>=32
        AND (SELECT COUNT(*) FROM information_schema.statistics k WHERE k.table_schema=i.table_schema
          AND k.table_name=i.table_name AND k.index_name=i.index_name)=1`
	case "postgres":
		query = `SELECT COUNT(*) FROM pg_index i
      JOIN pg_class idx ON idx.oid=i.indexrelid
      JOIN pg_attribute c ON c.attrelid=i.indrelid AND c.attnum=i.indkey[0]
      WHERE i.indrelid='audit_logs'::regclass AND idx.relname=? AND c.attname='write_key'
        AND NOT c.attnotnull AND i.indisunique AND i.indisvalid AND i.indisready AND i.indimmediate
        AND i.indnkeyatts=1 AND i.indpred IS NULL
        AND COALESCE(to_jsonb(i)->>'indnullsnotdistinct','false')='false'`
	default:
		return fmt.Errorf("cannot verify audit write key on %s", DB.Name())
	}
	var n int64
	if err := DB.Raw(query, name).Scan(&n).Error; err != nil {
		return fmt.Errorf("verify audit_logs.%s: %w", name, err)
	}
	if n != 1 {
		return fmt.Errorf("audit_logs.write_key requires a nullable column and a unique single-column index %s", name)
	}
	return nil
}
