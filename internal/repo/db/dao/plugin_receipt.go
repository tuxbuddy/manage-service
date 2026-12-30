package dao

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	PluginReceiptLimit    = 64
	PluginReceiptLifetime = 10 * time.Minute
)

var ErrPluginUploadConflict = errors.New("plugin upload identity already used for another payload or project")

type PluginUploadResult struct {
	Duplicate bool
	Evicted   bool
}

type pluginReceipt struct {
	ID      string `json:"id"`
	Project uint64 `json:"project"`
	SHA     string `json:"sha"`
	At      int64  `json:"at"`
}

func validHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		if (s[i] < '0' || s[i] > '9') && (s[i] < 'a' || s[i] > 'f') {
			return false
		}
	}
	return true
}

func ValidPluginUploadID(id string) bool { return validHex(id, 32) }

// Replays keep the original expiry and order. The sender can submit the
// same measurements again deliberately by creating a new upload identity.
func nextPluginReceipt(raw string, current pluginReceipt) (string, PluginUploadResult, error) {
	var records []pluginReceipt
	var result PluginUploadResult
	if len(raw) > 16384 || json.Unmarshal([]byte(raw), &records) != nil || records == nil || len(records) > PluginReceiptLimit {
		return "", result, gorm.ErrInvalidData
	}
	// Recent is TEXT produced only by this writer. Go's decoder silently
	// accepts missing, duplicate, null and case-insensitive object keys. In
	// particular a missing project would match an explicit project zero.
	// Fail closed rather than suppress a write or discard an unknown version.
	canonical, err := json.Marshal(records)
	if err != nil || string(canonical) != raw {
		return "", result, gorm.ErrInvalidData
	}
	next := make([]pluginReceipt, 1, 1+len(records))
	next[0] = current
	seen := make(map[string]bool, len(records))
	oldest := current.At - int64(PluginReceiptLifetime/time.Second)
	for _, prior := range records {
		if !ValidPluginUploadID(prior.ID) || seen[prior.ID] || !validHex(prior.SHA, sha256.Size*2) || prior.At <= 0 {
			return "", PluginUploadResult{}, gorm.ErrInvalidData
		}
		seen[prior.ID] = true
		if prior.At <= oldest {
			continue
		}
		if prior.ID == current.ID {
			if prior.SHA != current.SHA || prior.Project != current.Project {
				return "", result, ErrPluginUploadConflict
			}
			result.Duplicate = true
		}
		next = append(next, prior)
	}
	if result.Duplicate {
		return raw, result, nil
	}
	if len(next) > PluginReceiptLimit {
		result.Evicted = true
		next = next[:PluginReceiptLimit]
	}
	encoded, err := json.Marshal(next)
	return string(encoded), result, err
}

// InsertUpload records the raw rows before any derived metrics are produced.
// With an external store, only a confirmed external response can be committed
// here. A timeout or metadata commit failure must not signal safe non-delivery.
func (r *PluginDataRepository) InsertUpload(ctx context.Context, project uint64, upload string, body [sha256.Size]byte,
	rows []*model.InstancePluginData, external func(context.Context, []*model.InstancePluginData) error) (PluginUploadResult, error) {
	if !ValidPluginUploadID(upload) || len(rows) == 0 || rows[0] == nil || rows[0].AgentID == 0 {
		return PluginUploadResult{}, gorm.ErrInvalidData
	}
	agent := rows[0].AgentID
	for _, v := range rows {
		if v == nil || v.AgentID != agent || v.ID != 0 {
			return PluginUploadResult{}, gorm.ErrInvalidData
		}
	}
	g := r.db.WithContext(ctx)
	if _, nested := g.Statement.ConnPool.(gorm.TxCommitter); nested {
		return PluginUploadResult{}, gorm.ErrInvalidTransaction
	}
	sqlite := g.Name() == "sqlite"
	var output PluginUploadResult
	write := func() (bool, error) {
		output = PluginUploadResult{}
		sent := false
		safe, err := attemptWriteTransaction(g, func(tx *gorm.DB) error {
			// Seed first, including on SQLite, to acquire the writer before reading.
			seed := model.PluginUploadReceipt{AgentID: agent, Recent: "[]"}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&seed).Error; err != nil {
				return err
			}
			lookup := tx
			if !sqlite {
				lookup = tx.Clauses(clause.Locking{Strength: "UPDATE"})
			}
			var prior model.PluginUploadReceipt
			if err := lookup.Where("agent_id = ?", agent).Take(&prior).Error; err != nil {
				return err
			}
			current := pluginReceipt{ID: upload, Project: project, SHA: hex.EncodeToString(body[:]), At: time.Now().Unix()}
			next, matched, err := nextPluginReceipt(prior.Recent, current)
			if err != nil {
				return err
			}
			output = matched
			if output.Duplicate {
				return nil
			}
			change := tx.Model(&model.PluginUploadReceipt{}).Where("agent_id = ?", agent).Update("recent", next)
			if change.Error != nil {
				return change.Error
			}
			if change.RowsAffected != 1 {
				return incomplete(receiptPart)
			}
			if external != nil {
				sent = true
				return external(ctx, rows)
			}
			pending := make([]model.InstancePluginData, len(rows))
			for i, row := range rows {
				pending[i] = *row
			}
			return exactInsert(tx, pluginPart, &pending, len(pending))
		})
		return rawBatchOutcome(safe && !sent, err)
	}
	var err error
	if sqlite {
		err = withSQLiteWriter(ctx, g, write)
	} else {
		_, err = write()
	}
	if err != nil {
		return PluginUploadResult{}, err
	}
	return output, nil
}
