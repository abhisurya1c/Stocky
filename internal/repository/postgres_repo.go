package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/abhisurya1c/Stocky/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shopspring/decimal"
)

// PostgresRepository implements Repository against PostgreSQL ("assignment" database).
type PostgresRepository struct {
	db *sql.DB
}

func NewPostgresRepository(db *sql.DB) *PostgresRepository {
	return &PostgresRepository{db: db}
}

func (r *PostgresRepository) Ping(ctx context.Context) error {
	return r.db.PingContext(ctx)
}

func (r *PostgresRepository) RecordReward(ctx context.Context, params RecordRewardParams) (*domain.RewardResponse, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	// 1. Check idempotency key first.
	if existing, err := r.findByIdempotencyKey(ctx, tx, params.IdempotencyKey, params.RequestHash); err != nil {
		return nil, err
	} else if existing != nil {
		return existing, nil
	}

	// 2. Ensure user exists.
	if _, err := tx.ExecContext(ctx, `INSERT INTO users (id) VALUES ($1) ON CONFLICT (id) DO NOTHING`, params.UserID); err != nil {
		return nil, fmt.Errorf("ensure user: %w", err)
	}

	// 3. Lock and validate stock status & latest price.
	var status string
	var latestPriceStr sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT status, latest_price_inr::text
		FROM stocks
		WHERE symbol = $1
		FOR SHARE
	`, params.Symbol).Scan(&status, &latestPriceStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: unknown stock symbol %s", domain.ErrNotFound, params.Symbol)
	}
	if err != nil {
		return nil, fmt.Errorf("query stock %s: %w", params.Symbol, err)
	}
	if status != string(domain.StockStatusActive) {
		return nil, fmt.Errorf("%w: stock %s has status %s", domain.ErrStockInactive, params.Symbol, status)
	}
	if !latestPriceStr.Valid {
		return nil, fmt.Errorf("%w: stock %s has no price", domain.ErrPriceUnavailable, params.Symbol)
	}
	unitPrice, err := decimal.NewFromString(latestPriceStr.String)
	if err != nil || !unitPrice.GreaterThan(decimal.Zero) {
		return nil, fmt.Errorf("%w: invalid price for %s", domain.ErrPriceUnavailable, params.Symbol)
	}

	// 4. Calculate gross value and internal company fees.
	grossValueINR, fees := params.ComputeFees(unitPrice)
	rewardID := uuid.New()

	// 5. Insert reward_events (guard against concurrent idempotency race).
	var createdAt time.Time
	err = tx.QueryRowContext(ctx, `
		INSERT INTO reward_events (
			id, idempotency_key, request_hash, user_id, symbol, event_type,
			quantity, unit_price_inr, gross_value_inr, reason, rewarded_at, reward_date
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING created_at
	`,
		rewardID, params.IdempotencyKey, params.RequestHash, params.UserID, params.Symbol,
		string(domain.EventTypeReward), params.Quantity.StringFixed(domain.StockScale),
		unitPrice.StringFixed(domain.INRScale), grossValueINR.StringFixed(domain.INRScale),
		params.Reason, params.RewardedAt, params.RewardDate,
	).Scan(&createdAt)
	if err != nil {
		if isUniqueViolation(err) {
			tx.Rollback()
			return r.resolveIdempotentRace(ctx, params.IdempotencyKey, params.RequestHash)
		}
		return nil, fmt.Errorf("insert reward_events: %w", err)
	}

	// 6. Insert internal fee breakdown (hidden from user endpoints).
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO reward_fee_breakdowns (
			reward_event_id, brokerage_inr, stt_inr, gst_inr,
			stamp_duty_inr, exchange_fee_inr, sebi_fee_inr,
			total_fees_inr, total_cash_outflow_inr
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`,
		rewardID,
		fees.BrokerageINR.StringFixed(domain.INRScale),
		fees.STTINR.StringFixed(domain.INRScale),
		fees.GSTINR.StringFixed(domain.INRScale),
		fees.StampDutyINR.StringFixed(domain.INRScale),
		fees.ExchangeFeeINR.StringFixed(domain.INRScale),
		fees.SEBIFeeINR.StringFixed(domain.INRScale),
		fees.TotalFeesINR.StringFixed(domain.INRScale),
		fees.TotalCashOutflowINR.StringFixed(domain.INRScale),
	); err != nil {
		return nil, fmt.Errorf("insert reward_fee_breakdowns: %w", err)
	}

	// 7. Atomically update user_holdings.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_holdings (user_id, symbol, quantity, updated_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (user_id, symbol) DO UPDATE
		SET quantity = user_holdings.quantity + EXCLUDED.quantity,
		    updated_at = NOW()
	`, params.UserID, params.Symbol, params.Quantity.StringFixed(domain.StockScale)); err != nil {
		return nil, fmt.Errorf("upsert user_holdings: %w", err)
	}

	// 8. Post balanced double-entry ledger transaction (INR + STOCK units).
	if err := r.postRewardLedger(ctx, tx, rewardID, params.UserID, params.Symbol, params.Quantity, grossValueINR, fees); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit reward tx: %w", err)
	}

	return &domain.RewardResponse{
		RewardID:     rewardID,
		UserID:       params.UserID,
		Symbol:       params.Symbol,
		EventType:    domain.EventTypeReward,
		Quantity:     params.Quantity.Round(domain.StockScale),
		UnitPriceINR: unitPrice.Round(domain.INRScale),
		ValueINR:     grossValueINR.Round(domain.INRScale),
		Reason:       params.Reason,
		RewardedAt:   params.RewardedAt,
		Idempotent:   false,
	}, nil
}

func (r *PostgresRepository) AdjustReward(ctx context.Context, params AdjustRewardParams) (*domain.RewardResponse, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	if existing, err := r.findByIdempotencyKey(ctx, tx, params.IdempotencyKey, params.RequestHash); err != nil {
		return nil, err
	} else if existing != nil {
		return existing, nil
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO users (id) VALUES ($1) ON CONFLICT (id) DO NOTHING`, params.UserID); err != nil {
		return nil, fmt.Errorf("ensure user: %w", err)
	}

	var latestPriceStr sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT latest_price_inr::text
		FROM stocks
		WHERE symbol = $1
		FOR SHARE
	`, params.Symbol).Scan(&latestPriceStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: unknown stock symbol %s", domain.ErrNotFound, params.Symbol)
	}
	if err != nil {
		return nil, fmt.Errorf("query stock: %w", err)
	}
	unitPrice := decimal.Zero
	if latestPriceStr.Valid {
		unitPrice, _ = decimal.NewFromString(latestPriceStr.String)
	}

	// Lock user holding if reducing shares.
	var currentHoldingStr string
	err = tx.QueryRowContext(ctx, `
		SELECT quantity::text
		FROM user_holdings
		WHERE user_id = $1 AND symbol = $2
		FOR UPDATE
	`, params.UserID, params.Symbol).Scan(&currentHoldingStr)
	currentHolding := decimal.Zero
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("lock user_holdings: %w", err)
	}
	if err == nil {
		currentHolding, _ = decimal.NewFromString(currentHoldingStr)
	}

	newHolding := currentHolding.Add(params.DeltaQuantity)
	if newHolding.IsNegative() {
		return nil, fmt.Errorf("%w: current=%s, requested delta=%s",
			domain.ErrInsufficientHoldings, currentHolding.StringFixed(domain.StockScale), params.DeltaQuantity.StringFixed(domain.StockScale))
	}

	eventType := domain.EventTypeAdjustment
	if params.ParentRewardID != nil && params.DeltaQuantity.IsNegative() {
		eventType = domain.EventTypeReversal
		// Verify parent reward exists and check prior reversals so total reversed cannot exceed original reward.
		var origQtyStr string
		var origUser, origSymbol string
		err := tx.QueryRowContext(ctx, `
			SELECT user_id, symbol, quantity::text
			FROM reward_events
			WHERE id = $1 AND event_type = 'REWARD'
		`, *params.ParentRewardID).Scan(&origUser, &origSymbol, &origQtyStr)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: parent reward %s not found", domain.ErrNotFound, params.ParentRewardID)
		}
		if err != nil {
			return nil, fmt.Errorf("query parent reward: %w", err)
		}
		if origUser != params.UserID || origSymbol != params.Symbol {
			return nil, fmt.Errorf("%w: parent reward belongs to %s/%s", domain.ErrInvalidInput, origUser, origSymbol)
		}

		var alreadyReversedStr string
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(ABS(quantity)), 0)::text
			FROM reward_events
			WHERE parent_reward_id = $1 AND quantity < 0
		`, *params.ParentRewardID).Scan(&alreadyReversedStr); err != nil {
			return nil, fmt.Errorf("check prior reversals: %w", err)
		}
		origQty, _ := decimal.NewFromString(origQtyStr)
		alreadyReversed, _ := decimal.NewFromString(alreadyReversedStr)
		if alreadyReversed.Add(params.DeltaQuantity.Abs()).GreaterThan(origQty) {
			return nil, fmt.Errorf("%w: reversal exceeds original reward quantity %s", domain.ErrAlreadyReversed, origQty.StringFixed(domain.StockScale))
		}
	}

	grossValueINR := params.DeltaQuantity.Mul(unitPrice).RoundBank(domain.INRScale)
	eventID := uuid.New()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO reward_events (
			id, idempotency_key, request_hash, user_id, symbol, event_type, parent_reward_id,
			quantity, unit_price_inr, gross_value_inr, reason, rewarded_at, reward_date
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
	`,
		eventID, params.IdempotencyKey, params.RequestHash, params.UserID, params.Symbol,
		string(eventType), params.ParentRewardID,
		params.DeltaQuantity.StringFixed(domain.StockScale),
		unitPrice.StringFixed(domain.INRScale),
		grossValueINR.StringFixed(domain.INRScale),
		params.Reason, params.AdjustedAt, params.AdjustedDate,
	); err != nil {
		if isUniqueViolation(err) {
			tx.Rollback()
			return r.resolveIdempotentRace(ctx, params.IdempotencyKey, params.RequestHash)
		}
		return nil, fmt.Errorf("insert adjustment reward_events: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_holdings (user_id, symbol, quantity, updated_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (user_id, symbol) DO UPDATE
		SET quantity = $3, updated_at = NOW()
	`, params.UserID, params.Symbol, newHolding.StringFixed(domain.StockScale)); err != nil {
		return nil, fmt.Errorf("update user_holdings: %w", err)
	}

	if err := r.postAdjustmentLedger(ctx, tx, eventID, eventType, params.UserID, params.Symbol, params.DeltaQuantity, grossValueINR); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit adjustment tx: %w", err)
	}

	return &domain.RewardResponse{
		RewardID:     eventID,
		UserID:       params.UserID,
		Symbol:       params.Symbol,
		EventType:    eventType,
		Quantity:     params.DeltaQuantity.Round(domain.StockScale),
		UnitPriceINR: unitPrice.Round(domain.INRScale),
		ValueINR:     grossValueINR.Round(domain.INRScale),
		Reason:       params.Reason,
		RewardedAt:   params.AdjustedAt,
		Idempotent:   false,
	}, nil
}

func (r *PostgresRepository) ApplyCorporateAction(ctx context.Context, params CorporateActionParams) (*domain.CorporateActionResponse, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	// Check existing idempotent corporate action.
	var existingID uuid.UUID
	var existingType, existingSrc string
	var existingTarget sql.NullString
	var existingNumStr, existingDenStr string
	var existingEffective time.Time
	err = tx.QueryRowContext(ctx, `
		SELECT id, action_type, source_symbol, target_symbol, ratio_numerator::text, ratio_denominator::text, effective_at
		FROM corporate_actions
		WHERE idempotency_key = $1
	`, params.IdempotencyKey).Scan(&existingID, &existingType, &existingSrc, &existingTarget, &existingNumStr, &existingDenStr, &existingEffective)
	if err == nil {
		num, _ := decimal.NewFromString(existingNumStr)
		den, _ := decimal.NewFromString(existingDenStr)
		return &domain.CorporateActionResponse{
			ActionID:         existingID,
			ActionType:       domain.CorporateActionType(existingType),
			SourceSymbol:     existingSrc,
			TargetSymbol:     existingTarget.String,
			RatioNumerator:   num,
			RatioDenominator: den,
			EffectiveAt:      existingEffective,
		}, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("check corporate_actions idempotency: %w", err)
	}

	// Lock source stock.
	var srcStatus string
	var srcPriceStr sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT status, latest_price_inr::text
		FROM stocks WHERE symbol = $1 FOR UPDATE
	`, params.SourceSymbol).Scan(&srcStatus, &srcPriceStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: source stock %s not found", domain.ErrNotFound, params.SourceSymbol)
	}
	if err != nil {
		return nil, fmt.Errorf("lock source stock: %w", err)
	}

	actionID := uuid.New()
	var targetSymNull sql.NullString
	if params.TargetSymbol != "" {
		targetSymNull = sql.NullString{String: params.TargetSymbol, Valid: true}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO corporate_actions (
			id, idempotency_key, action_type, source_symbol, target_symbol,
			ratio_numerator, ratio_denominator, effective_at, notes
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`,
		actionID, params.IdempotencyKey, string(params.ActionType), params.SourceSymbol, targetSymNull,
		params.RatioNumerator.StringFixed(domain.StockScale),
		params.RatioDenominator.StringFixed(domain.StockScale),
		params.EffectiveAt, params.Notes,
	); err != nil {
		return nil, fmt.Errorf("insert corporate_actions: %w", err)
	}

	affectedUsers := 0
	factor := params.RatioNumerator.Div(params.RatioDenominator)

	switch params.ActionType {
	case domain.CorporateActionDelisting:
		if _, err := tx.ExecContext(ctx, `
			UPDATE stocks
			SET status = 'DELISTED', delisted_at = $2, updated_at = NOW()
			WHERE symbol = $1
		`, params.SourceSymbol, params.EffectiveAt); err != nil {
			return nil, fmt.Errorf("mark stock delisted: %w", err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_holdings WHERE symbol = $1 AND quantity > 0`, params.SourceSymbol).Scan(&affectedUsers); err != nil {
			return nil, fmt.Errorf("count affected users: %w", err)
		}

	case domain.CorporateActionSplit:
		// Adjust stock price inversely to keep valuation continuous.
		if srcPriceStr.Valid {
			oldPrice, _ := decimal.NewFromString(srcPriceStr.String)
			newPrice := oldPrice.Div(factor).RoundBank(domain.INRScale)
			if newPrice.GreaterThan(decimal.Zero) {
				if _, err := tx.ExecContext(ctx, `
					UPDATE stocks SET latest_price_inr = $2, latest_price_at = $3, updated_at = NOW() WHERE symbol = $1
				`, params.SourceSymbol, newPrice.StringFixed(domain.INRScale), params.EffectiveAt); err != nil {
					return nil, fmt.Errorf("adjust split price: %w", err)
				}
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO stock_prices (symbol, price_inr, source, recorded_at, price_date)
					VALUES ($1, $2, 'CORPORATE_ACTION_SPLIT', $3, $4)
				`, params.SourceSymbol, newPrice.StringFixed(domain.INRScale), params.EffectiveAt, params.EffectiveDate); err != nil {
					return nil, fmt.Errorf("insert split price snapshot: %w", err)
				}
			}
		}

		// Load holdings for split.
		type holdingRow struct {
			userID string
			qty    decimal.Decimal
		}
		var holdings []holdingRow
		rows, err := tx.QueryContext(ctx, `
			SELECT user_id, quantity::text FROM user_holdings WHERE symbol = $1 AND quantity > 0 FOR UPDATE
		`, params.SourceSymbol)
		if err != nil {
			return nil, fmt.Errorf("query split holdings: %w", err)
		}
		for rows.Next() {
			var uid, qStr string
			if err := rows.Scan(&uid, &qStr); err != nil {
				rows.Close()
				return nil, err
			}
			q, _ := decimal.NewFromString(qStr)
			holdings = append(holdings, holdingRow{userID: uid, qty: q})
		}
		rows.Close()

		custodyAccID, err := r.getAccountID(ctx, tx, "ASSET:CUSTODY_POOL:"+params.SourceSymbol)
		if err != nil {
			return nil, err
		}
		txID := uuid.New()
		if len(holdings) > 0 {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO ledger_transactions (id, reference_type, reference_id, description)
				VALUES ($1, 'CORPORATE_ACTION', $2, $3)
			`, txID, actionID, fmt.Sprintf("Stock split %s (%s:%s)", params.SourceSymbol, params.RatioNumerator.String(), params.RatioDenominator.String())); err != nil {
				return nil, fmt.Errorf("insert split ledger tx: %w", err)
			}
		}

		for _, h := range holdings {
			newQty := h.qty.Mul(factor).Round(domain.StockScale)
			delta := newQty.Sub(h.qty)
			if delta.IsZero() {
				continue
			}
			affectedUsers++
			if _, err := tx.ExecContext(ctx, `
				UPDATE user_holdings SET quantity = $3, updated_at = NOW() WHERE user_id = $1 AND symbol = $2
			`, h.userID, params.SourceSymbol, newQty.StringFixed(domain.StockScale)); err != nil {
				return nil, fmt.Errorf("update split holding: %w", err)
			}

			userAccID, err := r.ensureUserStockAccount(ctx, tx, h.userID, params.SourceSymbol)
			if err != nil {
				return nil, err
			}
			if err := r.insertStockLedgerPair(ctx, tx, txID, params.SourceSymbol, custodyAccID, userAccID, delta); err != nil {
				return nil, err
			}
		}

	case domain.CorporateActionMerger:
		if params.TargetSymbol == "" {
			return nil, fmt.Errorf("%w: target_symbol is required for MERGER", domain.ErrInvalidInput)
		}
		var targetStatus string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM stocks WHERE symbol = $1 FOR UPDATE`, params.TargetSymbol).Scan(&targetStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("%w: target stock %s not found", domain.ErrNotFound, params.TargetSymbol)
			}
			return nil, err
		}
		if targetStatus != string(domain.StockStatusActive) {
			return nil, fmt.Errorf("%w: target stock %s is %s", domain.ErrStockInactive, params.TargetSymbol, targetStatus)
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE stocks SET status = 'MERGED', merged_into_symbol = $2, updated_at = NOW() WHERE symbol = $1
		`, params.SourceSymbol, params.TargetSymbol); err != nil {
			return nil, fmt.Errorf("mark stock merged: %w", err)
		}

		type holdingRow struct {
			userID string
			qty    decimal.Decimal
		}
		var holdings []holdingRow
		rows, err := tx.QueryContext(ctx, `
			SELECT user_id, quantity::text FROM user_holdings WHERE symbol = $1 AND quantity > 0 FOR UPDATE
		`, params.SourceSymbol)
		if err != nil {
			return nil, fmt.Errorf("query merger holdings: %w", err)
		}
		for rows.Next() {
			var uid, qStr string
			if err := rows.Scan(&uid, &qStr); err != nil {
				rows.Close()
				return nil, err
			}
			q, _ := decimal.NewFromString(qStr)
			holdings = append(holdings, holdingRow{userID: uid, qty: q})
		}
		rows.Close()

		srcCustodyAccID, err := r.getAccountID(ctx, tx, "ASSET:CUSTODY_POOL:"+params.SourceSymbol)
		if err != nil {
			return nil, err
		}
		dstCustodyAccID, err := r.getAccountID(ctx, tx, "ASSET:CUSTODY_POOL:"+params.TargetSymbol)
		if err != nil {
			return nil, err
		}

		txID := uuid.New()
		if len(holdings) > 0 {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO ledger_transactions (id, reference_type, reference_id, description)
				VALUES ($1, 'CORPORATE_ACTION', $2, $3)
			`, txID, actionID, fmt.Sprintf("Merger %s -> %s (%s:%s)", params.SourceSymbol, params.TargetSymbol, params.RatioNumerator.String(), params.RatioDenominator.String())); err != nil {
				return nil, fmt.Errorf("insert merger ledger tx: %w", err)
			}
		}

		for _, h := range holdings {
			affectedUsers++
			convertedQty := h.qty.Mul(factor).Round(domain.StockScale)

			// Zero out source holding.
			if _, err := tx.ExecContext(ctx, `
				UPDATE user_holdings SET quantity = 0, updated_at = NOW() WHERE user_id = $1 AND symbol = $2
			`, h.userID, params.SourceSymbol); err != nil {
				return nil, fmt.Errorf("zero source holding: %w", err)
			}
			// Credit target holding.
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO user_holdings (user_id, symbol, quantity, updated_at)
				VALUES ($1, $2, $3, NOW())
				ON CONFLICT (user_id, symbol) DO UPDATE
				SET quantity = user_holdings.quantity + EXCLUDED.quantity, updated_at = NOW()
			`, h.userID, params.TargetSymbol, convertedQty.StringFixed(domain.StockScale)); err != nil {
				return nil, fmt.Errorf("credit target holding: %w", err)
			}

			srcUserAccID, err := r.ensureUserStockAccount(ctx, tx, h.userID, params.SourceSymbol)
			if err != nil {
				return nil, err
			}
			dstUserAccID, err := r.ensureUserStockAccount(ctx, tx, h.userID, params.TargetSymbol)
			if err != nil {
				return nil, err
			}
			// Debit user liability & credit custody pool for source symbol (negative delta closes out).
			if err := r.insertStockLedgerPair(ctx, tx, txID, params.SourceSymbol, srcCustodyAccID, srcUserAccID, h.qty.Neg()); err != nil {
				return nil, err
			}
			if convertedQty.GreaterThan(decimal.Zero) {
				if err := r.insertStockLedgerPair(ctx, tx, txID, params.TargetSymbol, dstCustodyAccID, dstUserAccID, convertedQty); err != nil {
					return nil, err
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit corporate action: %w", err)
	}

	return &domain.CorporateActionResponse{
		ActionID:         actionID,
		ActionType:       params.ActionType,
		SourceSymbol:     params.SourceSymbol,
		TargetSymbol:     params.TargetSymbol,
		RatioNumerator:   params.RatioNumerator,
		RatioDenominator: params.RatioDenominator,
		AffectedUsers:    affectedUsers,
		EffectiveAt:      params.EffectiveAt,
	}, nil
}

func (r *PostgresRepository) GetTodayStocks(ctx context.Context, userID, todayDate, tzName string) (*domain.TodayStocksResponse, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT
			re.id,
			re.symbol,
			s.company_name,
			re.event_type,
			re.quantity::text,
			re.unit_price_inr::text,
			COALESCE(s.latest_price_inr, re.unit_price_inr)::text AS current_price_inr,
			s.is_price_stale,
			re.reason,
			re.rewarded_at
		FROM reward_events re
		JOIN stocks s ON s.symbol = re.symbol
		WHERE re.user_id = $1
		  AND re.reward_date = $2::date
		ORDER BY re.rewarded_at DESC, re.created_at DESC
	`, userID, todayDate)
	if err != nil {
		return nil, fmt.Errorf("query today stocks: %w", err)
	}
	defer rows.Close()

	rewards := make([]domain.TodayStockReward, 0)
	for rows.Next() {
		var item domain.TodayStockReward
		var qtyStr, rewardPriceStr, curPriceStr string
		if err := rows.Scan(
			&item.RewardID,
			&item.Symbol,
			&item.CompanyName,
			&item.EventType,
			&qtyStr,
			&rewardPriceStr,
			&curPriceStr,
			&item.IsPriceStale,
			&item.Reason,
			&item.RewardedAt,
		); err != nil {
			return nil, fmt.Errorf("scan today stock: %w", err)
		}
		item.Quantity, _ = decimal.NewFromString(qtyStr)
		item.RewardPriceINR, _ = decimal.NewFromString(rewardPriceStr)
		item.CurrentPriceINR, _ = decimal.NewFromString(curPriceStr)
		item.CurrentValueINR = item.Quantity.Mul(item.CurrentPriceINR).RoundBank(domain.INRScale)
		rewards = append(rewards, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &domain.TodayStocksResponse{
		UserID:       userID,
		Date:         todayDate,
		Timezone:     tzName,
		Rewards:      rewards,
		TotalRewards: len(rewards),
	}, nil
}

func (r *PostgresRepository) GetHistoricalINR(ctx context.Context, userID, todayDate, tzName string) (*domain.HistoricalINRResponse, error) {
	// Fetch daily reward INR values and cumulative EOD portfolio INR values for all past days (< todayDate).
	rows, err := r.db.QueryContext(ctx, `
		WITH bounds AS (
			SELECT MIN(reward_date) AS min_date, ($2::date - INTERVAL '1 day')::date AS max_date
			FROM reward_events
			WHERE user_id = $1 AND reward_date < $2::date
		),
		calendar AS (
			SELECT gs::date AS day
			FROM bounds, generate_series(bounds.min_date, bounds.max_date, '1 day'::interval) gs
			WHERE bounds.min_date IS NOT NULL AND bounds.min_date <= bounds.max_date
		),
		user_symbols AS (
			SELECT DISTINCT symbol
			FROM reward_events
			WHERE user_id = $1 AND reward_date < $2::date
		),
		daily_symbol_stats AS (
			SELECT
				c.day,
				us.symbol,
				COALESCE(SUM(CASE WHEN re.reward_date = c.day THEN re.quantity ELSE 0 END), 0) AS day_qty,
				COUNT(CASE WHEN re.reward_date = c.day THEN 1 END) AS day_count,
				COALESCE(SUM(CASE WHEN re.reward_date <= c.day THEN re.quantity ELSE 0 END), 0) AS cum_qty,
				COALESCE(
					(SELECT sp.price_inr FROM stock_prices sp
					 WHERE sp.symbol = us.symbol AND sp.price_date <= c.day
					 ORDER BY sp.price_date DESC, sp.recorded_at DESC LIMIT 1),
					s.latest_price_inr,
					0
				) AS eod_price,
				(NOT EXISTS (
					SELECT 1 FROM stock_prices sp
					WHERE sp.symbol = us.symbol AND sp.price_date = c.day
				)) AS missing_eod_price
			FROM calendar c
			CROSS JOIN user_symbols us
			JOIN stocks s ON s.symbol = us.symbol
			LEFT JOIN reward_events re
			       ON re.user_id = $1 AND re.symbol = us.symbol AND re.reward_date <= c.day
			GROUP BY c.day, us.symbol, s.latest_price_inr
		)
		SELECT
			TO_CHAR(day, 'YYYY-MM-DD') AS day_str,
			ROUND(SUM(day_qty * eod_price), 4)::text AS daily_rewards_inr,
			ROUND(SUM(cum_qty * eod_price), 4)::text AS cumulative_portfolio_inr,
			SUM(day_count)::int AS reward_count,
			BOOL_OR(missing_eod_price AND (day_qty <> 0 OR cum_qty <> 0)) AS has_stale_price
		FROM daily_symbol_stats
		GROUP BY day
		ORDER BY day DESC
	`, userID, todayDate)
	if err != nil {
		return nil, fmt.Errorf("query historical INR: %w", err)
	}
	defer rows.Close()

	days := make([]domain.DailyHistoricalValue, 0)
	totalHistorical := decimal.Zero
	upToDate := ""

	for rows.Next() {
		var item domain.DailyHistoricalValue
		var dailyStr, cumStr string
		if err := rows.Scan(&item.Date, &dailyStr, &cumStr, &item.RewardCount, &item.HasStalePrice); err != nil {
			return nil, fmt.Errorf("scan historical row: %w", err)
		}
		item.DailyRewardsINR, _ = decimal.NewFromString(dailyStr)
		item.CumulativePortfolioINR, _ = decimal.NewFromString(cumStr)
		totalHistorical = totalHistorical.Add(item.DailyRewardsINR)
		if upToDate == "" {
			upToDate = item.Date
		}
		days = append(days, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &domain.HistoricalINRResponse{
		UserID:             userID,
		Timezone:           tzName,
		UpToDate:           upToDate,
		TotalHistoricalINR: totalHistorical.Round(domain.INRScale),
		Days:               days,
	}, nil
}

func (r *PostgresRepository) GetStats(ctx context.Context, userID, todayDate, tzName string) (*domain.StatsResponse, error) {
	// 1. Total shares rewarded today grouped by stock symbol.
	todayRows, err := r.db.QueryContext(ctx, `
		SELECT re.symbol, s.company_name, SUM(re.quantity)::text AS total_shares
		FROM reward_events re
		JOIN stocks s ON s.symbol = re.symbol
		WHERE re.user_id = $1 AND re.reward_date = $2::date
		GROUP BY re.symbol, s.company_name
		HAVING SUM(re.quantity) <> 0
		ORDER BY re.symbol ASC
	`, userID, todayDate)
	if err != nil {
		return nil, fmt.Errorf("query today stats: %w", err)
	}
	defer todayRows.Close()

	todaySummary := make([]domain.SymbolQuantitySummary, 0)
	for todayRows.Next() {
		var s domain.SymbolQuantitySummary
		var qtyStr string
		if err := todayRows.Scan(&s.Symbol, &s.CompanyName, &qtyStr); err != nil {
			return nil, fmt.Errorf("scan today stats: %w", err)
		}
		s.TotalShares, _ = decimal.NewFromString(qtyStr)
		todaySummary = append(todaySummary, s)
	}
	if err := todayRows.Err(); err != nil {
		return nil, err
	}

	// 2. Current INR value of the user's entire portfolio.
	var totalValStr string
	var hasStale bool
	var lastUpdated sql.NullTime
	err = r.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(ROUND(SUM(uh.quantity * COALESCE(s.latest_price_inr, 0)), 4), 0)::text,
			COALESCE(BOOL_OR(s.is_price_stale), FALSE),
			MAX(s.latest_price_at)
		FROM user_holdings uh
		JOIN stocks s ON s.symbol = uh.symbol
		WHERE uh.user_id = $1 AND uh.quantity > 0
	`, userID).Scan(&totalValStr, &hasStale, &lastUpdated)
	if err != nil {
		return nil, fmt.Errorf("query portfolio valuation: %w", err)
	}

	totalVal, _ := decimal.NewFromString(totalValStr)
	resp := &domain.StatsResponse{
		UserID:                   userID,
		Date:                     todayDate,
		Timezone:                 tzName,
		TodaySharesBySymbol:      todaySummary,
		CurrentPortfolioValueINR: totalVal.Round(domain.INRScale),
		HasStalePrices:           hasStale,
	}
	if lastUpdated.Valid {
		t := lastUpdated.Time
		resp.LastPriceUpdatedAt = &t
	}
	return resp, nil
}

func (r *PostgresRepository) GetPortfolio(ctx context.Context, userID string) (*domain.PortfolioResponse, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT
			uh.symbol,
			s.company_name,
			s.status,
			uh.quantity::text,
			COALESCE(s.latest_price_inr, 0)::text,
			s.latest_price_at,
			s.is_price_stale
		FROM user_holdings uh
		JOIN stocks s ON s.symbol = uh.symbol
		WHERE uh.user_id = $1 AND uh.quantity > 0
		ORDER BY uh.symbol ASC
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("query portfolio: %w", err)
	}
	defer rows.Close()

	holdings := make([]domain.PortfolioHolding, 0)
	totalValue := decimal.Zero
	hasStale := false

	for rows.Next() {
		var h domain.PortfolioHolding
		var qtyStr, priceStr string
		var lastAt sql.NullTime
		if err := rows.Scan(&h.Symbol, &h.CompanyName, &h.Status, &qtyStr, &priceStr, &lastAt, &h.IsPriceStale); err != nil {
			return nil, fmt.Errorf("scan portfolio: %w", err)
		}
		h.Quantity, _ = decimal.NewFromString(qtyStr)
		h.CurrentPriceINR, _ = decimal.NewFromString(priceStr)
		h.CurrentValueINR = h.Quantity.Mul(h.CurrentPriceINR).RoundBank(domain.INRScale)
		if lastAt.Valid {
			t := lastAt.Time
			h.LastPriceAt = &t
		}
		if h.IsPriceStale {
			hasStale = true
		}
		totalValue = totalValue.Add(h.CurrentValueINR)
		holdings = append(holdings, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &domain.PortfolioResponse{
		UserID:         userID,
		TotalValueINR:  totalValue.Round(domain.INRScale),
		HasStalePrices: hasStale,
		Holdings:       holdings,
	}, nil
}

func (r *PostgresRepository) ListActiveStocks(ctx context.Context) ([]domain.Stock, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT symbol, company_name, exchange, COALESCE(isin, ''), status,
		       COALESCE(latest_price_inr, 0)::text, latest_price_at, is_price_stale
		FROM stocks
		WHERE status = 'ACTIVE'
		ORDER BY symbol ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list active stocks: %w", err)
	}
	defer rows.Close()

	stocks := make([]domain.Stock, 0)
	for rows.Next() {
		var s domain.Stock
		var priceStr string
		var lastAt sql.NullTime
		if err := rows.Scan(&s.Symbol, &s.CompanyName, &s.Exchange, &s.ISIN, &s.Status, &priceStr, &lastAt, &s.IsPriceStale); err != nil {
			return nil, fmt.Errorf("scan stock: %w", err)
		}
		s.LatestPriceINR, _ = decimal.NewFromString(priceStr)
		if lastAt.Valid {
			t := lastAt.Time
			s.LatestPriceAt = &t
		}
		stocks = append(stocks, s)
	}
	return stocks, rows.Err()
}

func (r *PostgresRepository) RecordStockPrices(ctx context.Context, prices map[string]decimal.Decimal, source string, recordedAt time.Time, priceDate string) error {
	if len(prices) == 0 {
		return nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin price tx: %w", err)
	}
	defer tx.Rollback()

	for symbol, price := range prices {
		if !price.GreaterThan(decimal.Zero) {
			continue
		}
		pStr := price.RoundBank(domain.INRScale).StringFixed(domain.INRScale)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO stock_prices (symbol, price_inr, source, recorded_at, price_date)
			VALUES ($1, $2, $3, $4, $5::date)
		`, symbol, pStr, source, recordedAt, priceDate); err != nil {
			return fmt.Errorf("insert stock_prices for %s: %w", symbol, err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE stocks
			SET latest_price_inr = $2, latest_price_at = $3, is_price_stale = FALSE, updated_at = NOW()
			WHERE symbol = $1
		`, symbol, pStr, recordedAt); err != nil {
			return fmt.Errorf("update stocks latest price for %s: %w", symbol, err)
		}
	}

	return tx.Commit()
}

func (r *PostgresRepository) MarkStalePrices(ctx context.Context, staleBefore time.Time) (int64, error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE stocks
		SET is_price_stale = TRUE, updated_at = NOW()
		WHERE status = 'ACTIVE'
		  AND is_price_stale = FALSE
		  AND (latest_price_at IS NULL OR latest_price_at < $1)
	`, staleBefore)
	if err != nil {
		return 0, fmt.Errorf("mark stale prices: %w", err)
	}
	return res.RowsAffected()
}

func (r *PostgresRepository) CheckLedgerBalance(ctx context.Context) (*domain.LedgerBalanceCheck, error) {
	var inrDiffStr, cashOutStr, feesStr string
	var unbalancedStocks int
	if err := r.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(debit_inr) - SUM(credit_inr), 0)::text
		FROM ledger_entries WHERE unit_type = 'INR'
	`).Scan(&inrDiffStr); err != nil {
		return nil, err
	}
	if err := r.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM (
			SELECT symbol FROM ledger_entries WHERE unit_type = 'STOCK'
			GROUP BY symbol HAVING SUM(debit_units) - SUM(credit_units) <> 0
		) t
	`).Scan(&unbalancedStocks); err != nil {
		return nil, err
	}
	if err := r.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(total_cash_outflow_inr), 0)::text, COALESCE(SUM(total_fees_inr), 0)::text
		FROM reward_fee_breakdowns
	`).Scan(&cashOutStr, &feesStr); err != nil {
		return nil, err
	}

	inrDiff, _ := decimal.NewFromString(inrDiffStr)
	cashOut, _ := decimal.NewFromString(cashOutStr)
	fees, _ := decimal.NewFromString(feesStr)
	return &domain.LedgerBalanceCheck{
		BalancedINR:   inrDiff.IsZero(),
		INRDiff:       inrDiff,
		BalancedStock: unbalancedStocks == 0,
		TotalCashOut:  cashOut,
		TotalFeesINR:  fees,
	}, nil
}

// --- Internal helpers ---

func (r *PostgresRepository) findByIdempotencyKey(ctx context.Context, tx *sql.Tx, key, reqHash string) (*domain.RewardResponse, error) {
	var resp domain.RewardResponse
	var storedHash, qtyStr, unitPriceStr, valStr string
	err := tx.QueryRowContext(ctx, `
		SELECT id, request_hash, user_id, symbol, event_type,
		       quantity::text, unit_price_inr::text, gross_value_inr::text,
		       reason, rewarded_at
		FROM reward_events
		WHERE idempotency_key = $1
	`, key).Scan(
		&resp.RewardID, &storedHash, &resp.UserID, &resp.Symbol, &resp.EventType,
		&qtyStr, &unitPriceStr, &valStr, &resp.Reason, &resp.RewardedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup idempotency key: %w", err)
	}
	if storedHash != reqHash {
		return nil, domain.ErrIdempotencyConflict
	}
	resp.Quantity, _ = decimal.NewFromString(qtyStr)
	resp.UnitPriceINR, _ = decimal.NewFromString(unitPriceStr)
	resp.ValueINR, _ = decimal.NewFromString(valStr)
	resp.Idempotent = true
	return &resp, nil
}

func (r *PostgresRepository) resolveIdempotentRace(ctx context.Context, key, reqHash string) (*domain.RewardResponse, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	resp, err := r.findByIdempotencyKey(ctx, tx, key, reqHash)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, fmt.Errorf("unexpected missing idempotent row for key %s", key)
	}
	return resp, nil
}

func (r *PostgresRepository) postRewardLedger(
	ctx context.Context,
	tx *sql.Tx,
	rewardID uuid.UUID,
	userID, symbol string,
	qty, grossValueINR decimal.Decimal,
	fees domain.FeeBreakdown,
) error {
	txID := uuid.New()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO ledger_transactions (id, reference_type, reference_id, description)
		VALUES ($1, 'REWARD', $2, $3)
	`, txID, rewardID, fmt.Sprintf("Stock reward %s %s to %s", qty.StringFixed(domain.StockScale), symbol, userID)); err != nil {
		return fmt.Errorf("insert ledger_transactions: %w", err)
	}

	// Stock unit double-entry: DEBIT ASSET:CUSTODY_POOL:<symbol>, CREDIT LIABILITY:USER_HOLDINGS:<userID>:<symbol>
	custodyAccID, err := r.getAccountID(ctx, tx, "ASSET:CUSTODY_POOL:"+symbol)
	if err != nil {
		return err
	}
	userStockAccID, err := r.ensureUserStockAccount(ctx, tx, userID, symbol)
	if err != nil {
		return err
	}
	if err := r.insertStockLedgerPair(ctx, tx, txID, symbol, custodyAccID, userStockAccID, qty); err != nil {
		return err
	}

	// INR double-entry: DEBIT Expenses (Reward cost + Brokerage + STT + GST + Regulatory), CREDIT Company Cash
	cashAccID, err := r.getAccountID(ctx, tx, "ASSET:COMPANY_CASH_INR")
	if err != nil {
		return err
	}
	rewardCostAccID, err := r.getAccountID(ctx, tx, "EXPENSE:USER_REWARD_COST")
	if err != nil {
		return err
	}
	brokerageAccID, err := r.getAccountID(ctx, tx, "EXPENSE:BROKERAGE_FEE")
	if err != nil {
		return err
	}
	sttAccID, err := r.getAccountID(ctx, tx, "EXPENSE:STT_TAX")
	if err != nil {
		return err
	}
	gstAccID, err := r.getAccountID(ctx, tx, "EXPENSE:GST_TAX")
	if err != nil {
		return err
	}
	regAccID, err := r.getAccountID(ctx, tx, "EXPENSE:REGULATORY_FEES")
	if err != nil {
		return err
	}

	regTotal := fees.StampDutyINR.Add(fees.ExchangeFeeINR).Add(fees.SEBIFeeINR)
	debitLines := []struct {
		accID  uuid.UUID
		amount decimal.Decimal
	}{
		{rewardCostAccID, grossValueINR},
		{brokerageAccID, fees.BrokerageINR},
		{sttAccID, fees.STTINR},
		{gstAccID, fees.GSTINR},
		{regAccID, regTotal},
	}

	for _, line := range debitLines {
		if !line.amount.GreaterThan(decimal.Zero) {
			continue
		}
		if err := r.insertINRLine(ctx, tx, txID, line.accID, line.amount, decimal.Zero); err != nil {
			return err
		}
	}
	if err := r.insertINRLine(ctx, tx, txID, cashAccID, decimal.Zero, fees.TotalCashOutflowINR); err != nil {
		return err
	}
	return nil
}

func (r *PostgresRepository) postAdjustmentLedger(
	ctx context.Context,
	tx *sql.Tx,
	eventID uuid.UUID,
	eventType domain.RewardEventType,
	userID, symbol string,
	deltaQty, grossValueINR decimal.Decimal,
) error {
	txID := uuid.New()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO ledger_transactions (id, reference_type, reference_id, description)
		VALUES ($1, $2, $3, $4)
	`, txID, string(eventType), eventID, fmt.Sprintf("%s %s %s for %s", eventType, deltaQty.StringFixed(domain.StockScale), symbol, userID)); err != nil {
		return fmt.Errorf("insert adjustment ledger_transactions: %w", err)
	}

	custodyAccID, err := r.getAccountID(ctx, tx, "ASSET:CUSTODY_POOL:"+symbol)
	if err != nil {
		return err
	}
	userStockAccID, err := r.ensureUserStockAccount(ctx, tx, userID, symbol)
	if err != nil {
		return err
	}
	if err := r.insertStockLedgerPair(ctx, tx, txID, symbol, custodyAccID, userStockAccID, deltaQty); err != nil {
		return err
	}

	absVal := grossValueINR.Abs()
	if absVal.GreaterThan(decimal.Zero) {
		cashAccID, err := r.getAccountID(ctx, tx, "ASSET:COMPANY_CASH_INR")
		if err != nil {
			return err
		}
		rewardCostAccID, err := r.getAccountID(ctx, tx, "EXPENSE:USER_REWARD_COST")
		if err != nil {
			return err
		}
		if deltaQty.IsNegative() {
			// Recovery/refund: DEBIT cash/asset, CREDIT expense cost
			if err := r.insertINRLine(ctx, tx, txID, cashAccID, absVal, decimal.Zero); err != nil {
				return err
			}
			if err := r.insertINRLine(ctx, tx, txID, rewardCostAccID, decimal.Zero, absVal); err != nil {
				return err
			}
		} else {
			if err := r.insertINRLine(ctx, tx, txID, rewardCostAccID, absVal, decimal.Zero); err != nil {
				return err
			}
			if err := r.insertINRLine(ctx, tx, txID, cashAccID, decimal.Zero, absVal); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *PostgresRepository) getAccountID(ctx context.Context, tx *sql.Tx, code string) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRowContext(ctx, `SELECT id FROM ledger_accounts WHERE code = $1`, code).Scan(&id)
	if err != nil {
		return uuid.Nil, fmt.Errorf("lookup ledger account %s: %w", code, err)
	}
	return id, nil
}

func (r *PostgresRepository) ensureUserStockAccount(ctx context.Context, tx *sql.Tx, userID, symbol string) (uuid.UUID, error) {
	code := fmt.Sprintf("LIABILITY:USER_HOLDINGS:%s:%s", userID, symbol)
	var id uuid.UUID
	err := tx.QueryRowContext(ctx, `
		INSERT INTO ledger_accounts (code, name, account_type, unit_type, symbol, user_id)
		VALUES ($1, $2, 'LIABILITY', 'STOCK', $3, $4)
		ON CONFLICT (code) DO UPDATE SET code = EXCLUDED.code
		RETURNING id
	`, code, fmt.Sprintf("User %s Holdings (%s)", userID, symbol), symbol, userID).Scan(&id)
	if err != nil {
		return uuid.Nil, fmt.Errorf("ensure user stock account %s: %w", code, err)
	}
	return id, nil
}

func (r *PostgresRepository) insertStockLedgerPair(ctx context.Context, tx *sql.Tx, txID uuid.UUID, symbol string, custodyAccID, userAccID uuid.UUID, delta decimal.Decimal) error {
	absQty := delta.Abs().StringFixed(domain.StockScale)
	debitAcc, creditAcc := custodyAccID, userAccID
	if delta.IsNegative() {
		debitAcc, creditAcc = userAccID, custodyAccID
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO ledger_entries (transaction_id, account_id, unit_type, symbol, debit_units, credit_units)
		VALUES ($1, $2, 'STOCK', $3, $4, 0),
		       ($1, $5, 'STOCK', $3, 0, $4)
	`, txID, debitAcc, symbol, absQty, creditAcc); err != nil {
		return fmt.Errorf("insert stock ledger pair: %w", err)
	}
	return nil
}

func (r *PostgresRepository) insertINRLine(ctx context.Context, tx *sql.Tx, txID, accID uuid.UUID, debit, credit decimal.Decimal) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO ledger_entries (transaction_id, account_id, unit_type, debit_inr, credit_inr)
		VALUES ($1, $2, 'INR', $3, $4)
	`, txID, accID, debit.StringFixed(domain.INRScale), credit.StringFixed(domain.INRScale)); err != nil {
		return fmt.Errorf("insert INR ledger line: %w", err)
	}
	return nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
