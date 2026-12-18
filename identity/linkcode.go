package identity

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	// codeAlphabet 去掉易混淆字符（0/O、1/I/L），降低人工抄写错误。
	codeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	// codeLength 是关联码长度；约 49 bit 熵，配合 10 分钟 TTL 与单次使用。
	codeLength = 10
	// codeKeyPrefix 是关联码记录在 identity namespace 中的键前缀。
	codeKeyPrefix = "code:"
)

// LinkCode 是绑定某个平台身份的一次性关联码。
//
// 关联码只证明“签发者控制该平台账号”，不会自动把两个已关联到不同主体的
// 身份合并：冲突必须由管理员执行 Bind。
type LinkCode struct {
	Code      string    `json:"code"`
	Platform  string    `json:"platform"`
	Account   string    `json:"account"`
	UID       string    `json:"uid"`
	CreatedBy string    `json:"created_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Expires   time.Time `json:"expires"`
}

// Creator 返回关联码绑定的平台身份。
func (c LinkCode) Creator() Link {
	return Link{Platform: c.Platform, Account: c.Account, UID: c.UID, LinkedAt: c.CreatedAt, LinkedBy: c.CreatedBy}
}

// CreateLinkCode 实现 Graph。
func (g *StoreGraph) CreateLinkCode(ctx context.Context, tenant string, creator Link, createdBy string, ttl time.Duration) (LinkCode, error) {
	if err := g.checkTenant(tenant); err != nil {
		return LinkCode{}, err
	}
	if err := creator.Validate(); err != nil {
		return LinkCode{}, err
	}
	if ttl <= 0 {
		return LinkCode{}, fmt.Errorf("identity: link code ttl must be positive")
	}
	now := g.now().UTC()
	for range linkAttempts {
		code, err := newLinkCode()
		if err != nil {
			return LinkCode{}, err
		}
		key := codeKey(code)
		if _, err := g.store.Get(ctx, namespace, key); err == nil {
			continue
		} else if !errors.Is(err, state.ErrNotFound) {
			return LinkCode{}, err
		}
		record := LinkCode{
			Code:      code,
			Platform:  creator.Platform,
			Account:   creator.Account,
			UID:       creator.UID,
			CreatedBy: createdBy,
			CreatedAt: now,
			Expires:   now.Add(ttl),
		}
		raw, err := jsonx.Marshal(record)
		if err != nil {
			return LinkCode{}, err
		}
		if err := g.store.Put(ctx, namespace, key, raw, state.WithTTL(ttl)); err != nil {
			return LinkCode{}, err
		}
		return record, nil
	}
	return LinkCode{}, fmt.Errorf("identity: link code: too much contention")
}

// RedeemLinkCode 实现 Graph。
//
// 关联码在一次成功兑换后立即失效。若两个平台身份已经分别关联到不同主体，
// 返回 ErrLinkConflict 且不消耗关联码：管理员先执行 Bind，再重试兑换即可。
func (g *StoreGraph) RedeemLinkCode(ctx context.Context, tenant string, redeemer Link, code string) (User, error) {
	if err := g.checkTenant(tenant); err != nil {
		return User{}, err
	}
	if err := redeemer.Validate(); err != nil {
		return User{}, err
	}
	normalized, ok := normalizeLinkCode(code)
	if !ok {
		return User{}, ErrInvalidCode
	}
	key := codeKey(normalized)
	raw, err := g.store.Get(ctx, namespace, key)
	if errors.Is(err, state.ErrNotFound) {
		return User{}, ErrInvalidCode
	}
	if err != nil {
		return User{}, err
	}
	var record LinkCode
	if err := jsonx.Unmarshal(raw, &record); err != nil {
		return User{}, ErrInvalidCode
	}
	if record.Expires.IsZero() || !g.now().UTC().Before(record.Expires) {
		_ = g.store.Delete(ctx, namespace, key)
		return User{}, ErrInvalidCode
	}
	creator := record.Creator()
	if err := creator.Validate(); err != nil {
		return User{}, ErrInvalidCode
	}
	if creator.SameIdentity(redeemer) {
		return User{}, ErrSelfLink
	}

	creatorUser, creatorOK, err := g.Resolve(ctx, tenant, creator.Platform, creator.Account, creator.UID)
	if err != nil {
		return User{}, err
	}
	redeemerUser, redeemerOK, err := g.Resolve(ctx, tenant, redeemer.Platform, redeemer.Account, redeemer.UID)
	if err != nil {
		return User{}, err
	}
	if creatorOK && redeemerOK {
		if creatorUser.ID != redeemerUser.ID {
			return User{}, fmt.Errorf("%w: %s and %s belong to different users; an admin must run /link bind first",
				ErrLinkConflict, creator.Key(), redeemer.Key())
		}
		// 已经指向同一主体：仍然消耗关联码，避免被重复使用。
		if _, err := state.DeleteIf(ctx, g.store, namespace, key, raw); err != nil {
			return User{}, err
		}
		return creatorUser, nil
	}

	// 先原子消耗关联码，保证并发兑换只有一个成功者。
	consumed, err := state.DeleteIf(ctx, g.store, namespace, key, raw)
	if err != nil {
		return User{}, err
	}
	if !consumed {
		return User{}, ErrInvalidCode
	}

	switch {
	case creatorOK:
		return g.Link(ctx, tenant, creatorUser.ID, redeemer)
	case redeemerOK:
		return g.Link(ctx, tenant, redeemerUser.ID, creator)
	default:
		user, err := g.Link(ctx, tenant, "", creator)
		if err != nil {
			return User{}, err
		}
		return g.Link(ctx, tenant, user.ID, redeemer)
	}
}

func codeKey(code string) string { return codeKeyPrefix + code }

// revokeLinkCodes 删除由给定平台身份签发的全部未使用/未过期关联码（#379）。
//
// Erase/Unlink 在改变身份图前调用：即使调用方随后未完成删除，最坏结果也只是
// 让用户重新生成关联码；反过来若先删除身份再撤销，失败时重试会因主体不存在
// 提前返回，遗留关联码仍可重新关联已擦除的身份。
func (g *StoreGraph) revokeLinkCodes(ctx context.Context, links []Link) error {
	if len(links) == 0 {
		return nil
	}
	items, err := g.store.List(ctx, namespace, codeKeyPrefix, 0)
	if err != nil {
		return err
	}
	for _, item := range items {
		var record LinkCode
		if err := jsonx.Unmarshal(item.Value, &record); err != nil {
			continue
		}
		matched := false
		for _, link := range links {
			if record.Creator().SameIdentity(link) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if _, err := state.DeleteIf(ctx, g.store, namespace, item.Key, item.Value); err != nil {
			return err
		}
	}
	return nil
}

func newLinkCode() (string, error) {
	var b strings.Builder
	b.Grow(codeLength)
	max := big.NewInt(int64(len(codeAlphabet)))
	for range codeLength {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", fmt.Errorf("identity: generate link code: %w", err)
		}
		b.WriteByte(codeAlphabet[n.Int64()])
	}
	return b.String(), nil
}

// normalizeLinkCode 统一大小写并校验字符集；格式错误一律返回 ErrInvalidCode，
// 避免调用方通过不同错误文本探测有效码。
func normalizeLinkCode(code string) (string, bool) {
	normalized := strings.ToUpper(strings.TrimSpace(code))
	if len(normalized) != codeLength {
		return "", false
	}
	for i := 0; i < len(normalized); i++ {
		if !strings.ContainsRune(codeAlphabet, rune(normalized[i])) {
			return "", false
		}
	}
	return normalized, true
}
