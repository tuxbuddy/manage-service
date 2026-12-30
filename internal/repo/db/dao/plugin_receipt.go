package dao

import (
	"context"
	"crypto/rand"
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

// ErrPluginExternalUnknown never means that a delivery is safe to resend.
var ErrPluginExternalUnknown = errors.New("plugin storage confirmation pending")
var ErrPluginWindowFull = errors.New("all plugin receipt slots are awaiting confirmation")

// PluginExternal separates the only permitted insert from a read-only probe.
// A probe must match the reserved reference and the complete number of raw rows.
type PluginExternal struct {
	Insert  func(context.Context, []*model.InstancePluginData, string) error
	Confirm func(context.Context, uint64, string, int) (bool, error)
}

type PluginUploadResult struct {
	Reconciled bool
	pending    string
	Duplicate  bool
	Evicted    bool
}

type pluginReceipt struct {
	Pending string `json:"pending,omitempty"`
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

func decodeReceipts(raw string) ([]pluginReceipt, error) {
	var records []pluginReceipt
	if len(raw) > 16384 || json.Unmarshal([]byte(raw), &records) != nil || records == nil || len(records) > PluginReceiptLimit {
		return nil, gorm.ErrInvalidData
	}
	// Recent is TEXT produced only by this writer. Go's decoder silently
	// accepts missing, duplicate, null and case-insensitive object keys. In
	// particular a missing project would match an explicit project zero.
	// Fail closed rather than suppress a write or discard an unknown version.
	canonical, err := json.Marshal(records)
	if err != nil || string(canonical) != raw {
		return nil, gorm.ErrInvalidData
	}

	seen := make(map[string]bool, len(records))
	for _, prior := range records {
		if !ValidPluginUploadID(prior.ID) || seen[prior.ID] || !validHex(prior.SHA, sha256.Size*2) || prior.At <= 0 ||
			(prior.Pending != "" && !validHex(prior.Pending, 32)) {
			return nil, gorm.ErrInvalidData
		}
		seen[prior.ID] = true
	}
	return records, nil
}

// Replays keep the original order and deadline. A pending external write
// must not be displaced by another batch while the writer is in flight.
func nextPluginReceipt(raw string, current pluginReceipt) (string, PluginUploadResult, error) {
	var result PluginUploadResult
	records, err := decodeReceipts(raw)
	if err != nil {
		return "", result, err
	}
	next := make([]pluginReceipt, 1, len(records)+1)
	next[0] = current
	oldest := current.At - int64(PluginReceiptLifetime/time.Second)
	victim := 0
	for _, prior := range records {
		if prior.At <= oldest {
			continue
		}
		if prior.ID == current.ID {
			if prior.SHA != current.SHA || prior.Project != current.Project {
				return "", result, ErrPluginUploadConflict
			}
			result.Duplicate = true
			result.pending = prior.Pending
			return raw, result, nil
		}
		if prior.Pending == "" {
			victim = len(next)
		}
		next = append(next, prior)
	}
	if len(next) > PluginReceiptLimit {
		if victim == 0 {
			return "", result, ErrPluginWindowFull
		}
		result.Evicted = true
		next = append(next[:victim], next[victim+1:]...)
	}
	encoded, err := json.Marshal(next)
	return string(encoded), result, err
}

// settlePluginReceipt runs after the external call, under a fresh control DB
// row lock. Only the request which clears Pending may project the metrics.
func settlePluginReceipt(raw string, current pluginReceipt) (string, PluginUploadResult, error) {
	var result PluginUploadResult
	records, err := decodeReceipts(raw)
	if err != nil {
		return "", result, err
	}
	for i, v := range records {
		if v.ID != current.ID {
			continue
		}
		if v.Project != current.Project || v.SHA != current.SHA {
			break
		}
		if v.Pending == "" {
			result.Duplicate = true
			return raw, result, nil
		}
		if v.Pending != current.Pending {
			break
		}
		records[i].Pending = ""
		encoded, err := json.Marshal(records)
		return string(encoded), result, err
	}
	return "", result, ErrPluginExternalUnknown
}

// InsertUpload commits SQL rows with their receipt. For an external store
// reserve one random reference before sending and release the writer lock
// before the network call. A lost response or control-plane crash can then
// only cause a read-back of that reference, never a second automatic insert.
func (r *PluginDataRepository) InsertUpload(ctx context.Context, project uint64, upload string, body [sha256.Size]byte,
	rows []*model.InstancePluginData, external *PluginExternal) (PluginUploadResult, error) {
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
	current := pluginReceipt{ID: upload, Project: project, SHA: hex.EncodeToString(body[:])}
	if external != nil {
		if external.Insert == nil || external.Confirm == nil {
			return PluginUploadResult{}, gorm.ErrInvalidData
		}
		var ref [16]byte
		if _, err := rand.Read(ref[:]); err != nil {
			return PluginUploadResult{}, err
		}
		current.Pending = hex.EncodeToString(ref[:])
	}

	result, err := editPluginReceipt(ctx, g, agent, current, false, rows)
	if err != nil {
		return PluginUploadResult{}, err
	}
	if result.Duplicate && result.pending == "" {
		return result, nil
	}
	if external == nil {
		if result.pending != "" {
			return PluginUploadResult{}, ErrPluginExternalUnknown
		}
		return result, nil
	}
	uncertain := PluginUploadResult{Evicted: result.Evicted}
	if result.Duplicate {
		current.Pending = result.pending
		complete, err := external.Confirm(ctx, agent, current.Pending, len(rows))
		if err != nil || !complete {
			return uncertain, ErrPluginExternalUnknown
		}
	} else if err := external.Insert(ctx, rows, current.Pending); err != nil {
		return uncertain, ErrPluginExternalUnknown
	}

	final, err := editPluginReceipt(ctx, g, agent, current, true, nil)
	if err != nil {
		// Even a confirmed rollback here concerns only the receipt change.
		// Propagating a retry-safe marker could duplicate external rows.
		return uncertain, ErrPluginExternalUnknown
	}
	final.Evicted = result.Evicted
	final.Reconciled = result.Duplicate && !final.Duplicate
	final.Duplicate = final.Duplicate || result.Duplicate
	return final, nil
}

func editPluginReceipt(ctx context.Context, g *gorm.DB, agent uint64, current pluginReceipt, settle bool, rows []*model.InstancePluginData) (PluginUploadResult, error) {
	sqlite := g.Name() == "sqlite"
	var output PluginUploadResult
	write := func() (bool, error) {
		output = PluginUploadResult{}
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
			var next string
			var err error
			if settle {
				next, output, err = settlePluginReceipt(prior.Recent, current)
			} else {
				current.At = time.Now().Unix()
				next, output, err = nextPluginReceipt(prior.Recent, current)
			}
			if err != nil {
				return err
			}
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
			if settle || current.Pending != "" {
				return nil
			}
			pending := make([]model.InstancePluginData, len(rows))
			for i, row := range rows {
				pending[i] = *row
			}
			return exactInsert(tx, pluginPart, &pending, len(pending))
		})
		return rawBatchOutcome(safe, err)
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
