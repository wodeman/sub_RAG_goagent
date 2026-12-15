package rag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const cleanupEligible = `
	NOT EXISTS (SELECT 1 FROM knowledge_index_state s WHERE s.document_id=g.document_id
		AND s.active_generation_id=g.generation_id)
	AND ((g.status IN (1,2) AND g.updated_at<UTC_TIMESTAMP()-INTERVAL 168 HOUR)
		OR (g.status=0 AND g.updated_at<UTC_TIMESTAMP()-INTERVAL 10 MINUTE
			AND NOT EXISTS (SELECT 1 FROM knowledge_index_job j WHERE j.id=g.job_id AND j.status=1
				AND j.worker_token=g.worker_token AND j.running_lease_until>UTC_TIMESTAMP()))
		OR (g.status=3 AND (g.cleanup_lease_until IS NULL OR g.cleanup_lease_until<=UTC_TIMESTAMP())))`

type cleanupClaim struct {
	generation, token, key, collection string
}

func (s *Service) Cleanup(ctx context.Context) (int, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT g.generation_id FROM knowledge_index_generation g
		WHERE `+cleanupEligible+` ORDER BY g.updated_at,g.id LIMIT 20`)
	if err != nil {
		return 0, err
	}
	var generations []string
	for rows.Next() {
		var generation string
		if err := rows.Scan(&generation); err != nil {
			rows.Close()
			return 0, err
		}
		generations = append(generations, generation)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	cleaned := 0
	var failure error
	for _, generation := range generations {
		if err := ctx.Err(); err != nil {
			return cleaned, errors.Join(failure, err)
		}
		claim, err := s.claimCleanup(ctx, generation)
		if errors.Is(err, errLeaseLost) || errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err == nil {
			err = s.cleanGeneration(ctx, claim)
		}
		if err != nil {
			failure = errors.Join(failure, fmt.Errorf("cleanup %s: %w", generation, err))
		} else {
			cleaned++
		}
	}
	return cleaned, failure
}

func (s *Service) claimCleanup(ctx context.Context, generation string) (cleanupClaim, error) {
	claim := cleanupClaim{generation: generation, token: newID(""), collection: s.Config.Collection}
	err := transact(ctx, s.DB, func(tx *sql.Tx) error {
		var document int64
		var key sql.NullString
		var configID sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT document_id,chunk_artifact_key,embedding_config_id
			FROM knowledge_index_generation WHERE generation_id=? FOR UPDATE`, generation).
			Scan(&document, &key, &configID); err != nil {
			return err
		}
		// Match publication's lock order before rechecking the active pointer.
		var locked int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM document WHERE id=? FOR UPDATE`, document).Scan(&locked); err != nil &&
			!errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if configID.Valid {
			if err := tx.QueryRowContext(ctx, `SELECT collection_name FROM knowledge_embedding_config WHERE id=?`, configID.Int64).
				Scan(&claim.collection); err != nil {
				// A missing config is an inconsistent generation, not a lost claim.
				if errors.Is(err, sql.ErrNoRows) {
					return errors.New("cleanup embedding config is missing")
				}
				return err
			}
		}
		claim.key = key.String
		if claim.key == "" {
			claim.key = chunkKey(generation)
		}
		return changed(tx.ExecContext(ctx, `UPDATE knowledge_index_generation g
			SET status=3,cleanup_token=?,cleanup_lease_until=UTC_TIMESTAMP()+INTERVAL 10 MINUTE,updated_at=UTC_TIMESTAMP()
			WHERE g.generation_id=? AND `+cleanupEligible, claim.token, generation))
	})
	return claim, err
}

func (s *Service) cleanGeneration(ctx context.Context, claim cleanupClaim) error {
	bounded, stop := context.WithTimeout(ctx, time.Minute)
	err := s.Vectors.Delete(bounded, claim.collection, claim.generation)
	if err == nil {
		err = s.Objects.Remove(bounded, s.Bucket, claim.key)
	}
	stop()

	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	const owned = ` WHERE generation_id=? AND status=3 AND cleanup_token=? AND cleanup_lease_until>UTC_TIMESTAMP()`
	if err != nil {
		// Keep the row in CLEANING and make both idempotent deletes eligible
		// again soon, including when the previous status was BUILDING.
		_, releaseErr := s.DB.ExecContext(finish, `UPDATE knowledge_index_generation SET cleanup_token=NULL,
			cleanup_lease_until=UTC_TIMESTAMP()+INTERVAL 1 MINUTE,updated_at=UTC_TIMESTAMP()`+owned, claim.generation, claim.token)
		return errors.Join(err, releaseErr)
	}
	return changed(s.DB.ExecContext(finish, `UPDATE knowledge_index_generation SET status=4,cleanup_token=NULL,
		cleanup_lease_until=NULL,cleaned_at=UTC_TIMESTAMP(),updated_at=UTC_TIMESTAMP()`+owned, claim.generation, claim.token))
}
