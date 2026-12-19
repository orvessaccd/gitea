// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"time"

	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	"gitea.dev/modules/log"
	"gitea.dev/modules/reqctx"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

type SecurityPolicy struct {
	EnterpriseID               int64  `xorm:"pk"`
	AllowedNetworks            string `xorm:"TEXT"`
	RequireTwoFactor           bool
	LoginSourceID              int64
	RequireSSO                 bool `xorm:"'require_sso'"`
	BlockTokens                bool
	SessionHours               int
	RevokeBeforeUnix           int64
	BlockPublicRepos           bool
	BlockExternalForks         bool
	BlockExternalCollaborators bool
	BlockOrgDeparture          bool
	Revision                   int64
	UpdatedUnix                timeutil.TimeStamp `xorm:"updated"`
}

func (SecurityPolicy) TableName() string { return "enterprise_security_policy" }

func init() {
	db.RegisterModel(new(SecurityPolicy))
}

func GetSecurityPolicy(ctx context.Context, enterpriseID int64) (*SecurityPolicy, error) {
	policy, found, err := db.GetByID[SecurityPolicy](ctx, enterpriseID)
	if err != nil {
		return nil, err
	}
	if !found {
		return &SecurityPolicy{EnterpriseID: enterpriseID}, nil
	}
	return policy, nil
}

// SaveSecurityPolicy requires an enterprise lock. Reject stale forms, including after a session revocation.
func SaveSecurityPolicy(ctx context.Context, policy *SecurityPolicy) error {
	if policy.EnterpriseID <= 0 || policy.Revision < 0 {
		return util.ErrInvalidArgument
	}
	previous := policy.Revision
	policy.Revision++
	if previous == 0 {
		return db.Insert(ctx, policy)
	}
	n, err := db.GetEngine(ctx).ID(policy.EnterpriseID).And("revision = ?", previous).AllCols().Update(policy)
	if err == nil && n == 0 {
		return util.ErrAlreadyExist
	}
	return err
}

func DeleteSecuritySettings(ctx context.Context, enterpriseID int64) error {
	for _, bean := range []any{new(SecurityPolicy), new(Identity), new(DomainChallenge), new(Domain)} {
		if _, err := db.GetEngine(ctx).Where("enterprise_id = ?", enterpriseID).Delete(bean); err != nil {
			return err
		}
	}
	return nil
}

// RequestIdentity is filled by the successful authentication method, never from client-supplied identity headers.
type RequestIdentity struct {
	UserID       int64
	Session      bool
	SourceID     int64
	SignedAtUnix int64
	SecondFactor bool
}

type (
	requestIPKey       struct{}
	requestIdentityKey struct{}
	orgPolicyKey       struct{ orgID int64 }
	requestCredentials struct {
		uid      int64
		ip       string
		identity RequestIdentity
	}
)
type policyDecisionKey struct {
	enterpriseID, revision int64
	credentials            requestCredentials
}
type policyDecision struct {
	reason  string
	audited bool
}
type (
	deniedEnterprisesKey struct{ credentials requestCredentials }
	enrolledFactorKey    struct{ uid int64 }
	linkedSourceKey      struct{ sourceID, uid int64 }
)

// Transactional changes recheck the current policy and credentials under the
// enterprise lock. Only read paths can reuse prior decisions in a request.
func decisionStore(ctx context.Context) reqctx.RequestDataStore {
	if db.InTransaction(ctx) {
		return nil
	}
	return reqctx.GetRequestDataStore(ctx)
}

func credentialsFor(ctx context.Context, uid int64) requestCredentials {
	ip, _ := ctx.Value(requestIPKey{}).(string)
	identity, _ := ctx.Value(requestIdentityKey{}).(RequestIdentity)
	return requestCredentials{uid: uid, ip: ip, identity: identity}
}

func credentialCheck(ctx context.Context, key any, check func() (bool, error)) (bool, error) {
	store := decisionStore(ctx)
	if store != nil {
		if result, ok := store.GetContextValue(key).(bool); ok {
			return result, nil
		}
	}
	result, err := check()
	if store != nil && err == nil {
		store.SetContextValue(key, result)
	}
	return result, err
}

func SetRequestIP(store reqctx.RequestDataStore, ip string) {
	store.SetContextValue(requestIPKey{}, ip)
}

func SetRequestIdentity(ctx context.Context, identity RequestIdentity) {
	if store := reqctx.GetRequestDataStore(ctx); store != nil {
		store.SetContextValue(requestIdentityKey{}, identity)
	}
}

func (policy *SecurityPolicy) AllowsIP(ip string) bool {
	if policy.AllowedNetworks == "" {
		return true
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	for network := range strings.FieldsSeq(policy.AllowedNetworks) {
		prefix, err := netip.ParsePrefix(network)
		if err == nil && prefix.Contains(addr.Unmap()) {
			return true
		}
	}
	return false
}

// RequestDenial returns a stable audit reason. Each request checks the live link, never the sync snapshot.
func (policy *SecurityPolicy) RequestDenial(ctx context.Context, uid int64) (string, error) {
	return policy.requestDenial(ctx, credentialsFor(ctx, uid))
}

func (policy *SecurityPolicy) requestDenial(ctx context.Context, credentials requestCredentials) (string, error) {
	if !policy.AllowsIP(credentials.ip) {
		return "network", nil
	}
	uid, identity := credentials.uid, credentials.identity
	session := identity.Session && identity.UserID == uid && uid > 0
	if policy.BlockTokens && uid != 0 && !session {
		return "credential", nil
	}
	if session {
		if policy.RevokeBeforeUnix > 0 && identity.SignedAtUnix <= policy.RevokeBeforeUnix {
			return "revoked", nil
		}
		if policy.SessionHours > 0 && time.Now().Unix()-identity.SignedAtUnix >= int64(policy.SessionHours)*3600 {
			return "expired", nil
		}
	}
	if policy.RequireTwoFactor {
		if uid <= 0 || (session && !identity.SecondFactor) {
			return "two_factor", nil
		}
		has, err := credentialCheck(ctx, enrolledFactorKey{uid}, func() (bool, error) {
			return auth_model.HasTwoFactorOrWebAuthn(ctx, uid)
		})
		if err != nil || !has {
			return "two_factor", err
		}
	}
	if policy.RequireSSO {
		if !session || identity.SourceID == 0 || identity.SourceID != policy.LoginSourceID {
			return "sso", nil
		}
		linked, err := credentialCheck(ctx, linkedSourceKey{policy.LoginSourceID, uid}, func() (bool, error) {
			return HasActiveIdentity(ctx, policy.LoginSourceID, uid)
		})
		if err != nil || !linked {
			return "identity", err
		}
	}
	return "", nil
}

func (policy *SecurityPolicy) allows(ctx context.Context, uid int64, audit bool) bool {
	key := policyDecisionKey{policy.EnterpriseID, policy.Revision, credentialsFor(ctx, uid)}
	store := decisionStore(ctx)
	var decision policyDecision
	var cached bool
	if store != nil {
		decision, cached = store.GetContextValue(key).(policyDecision)
		if cached && (decision.reason == "" || !audit || decision.audited) {
			return decision.reason == ""
		}
	}
	if !cached {
		reason, err := policy.requestDenial(ctx, key.credentials)
		if err != nil {
			log.Error("Enterprise security check: %v", err)
			return false
		}
		decision.reason = reason
	}
	if decision.reason != "" && audit {
		if err := LogResult(ctx, policy.EnterpriseID, uid, "security.access", decision.reason, "denied"); err != nil {
			log.Error("Record enterprise access denial: %v", err)
		}
		decision.audited = true
	}
	if store != nil {
		store.SetContextValue(key, decision)
	}
	return decision.reason == ""
}

func AllowEnterpriseRequest(ctx context.Context, enterpriseID, uid int64) bool {
	policy, err := GetSecurityPolicy(ctx, enterpriseID)
	if err != nil {
		log.Error("GetSecurityPolicy: %v", err)
		return false
	}
	return policy.allows(ctx, uid, true)
}

func securityPolicyForOrg(ctx context.Context, orgID int64) (*SecurityPolicy, error) {
	key := orgPolicyKey{orgID}
	store := decisionStore(ctx)
	if store != nil {
		if policy, ok := store.GetContextValue(key).(*SecurityPolicy); ok {
			return policy, nil
		}
	}
	policy := new(SecurityPolicy)
	_, err := db.GetEngine(ctx).Table(policy).
		Join("INNER", "enterprise_org", "enterprise_org.enterprise_id = enterprise_security_policy.enterprise_id").
		Select("enterprise_security_policy.*").Where("enterprise_org.org_id = ?", orgID).Get(policy)
	if err == nil && store != nil {
		store.SetContextValue(key, policy)
	}
	return policy, err
}

func AllowOrgRequest(ctx context.Context, orgID, uid int64) bool {
	if orgID <= 0 {
		return true
	}
	policy, err := securityPolicyForOrg(ctx, orgID)
	if err != nil {
		log.Error("securityPolicyForOrg: %v", err)
		return false
	}
	return policy.EnterpriseID == 0 || policy.allows(ctx, uid, true)
}

func deniedEnterprises(ctx context.Context, uid int64) ([]int64, error) {
	key := deniedEnterprisesKey{credentialsFor(ctx, uid)}
	store := decisionStore(ctx)
	if store != nil {
		if denied, ok := store.GetContextValue(key).([]int64); ok {
			return denied, nil
		}
	}
	var policies []*SecurityPolicy
	err := db.GetEngine(ctx).Where("allowed_networks <> '' OR require_two_factor = ? OR require_sso = ? OR block_tokens = ? OR session_hours > 0 OR revoke_before_unix > 0", true, true, true).Find(&policies)
	if err != nil {
		return nil, err
	}
	var denied []int64
	for _, policy := range policies {
		if !policy.allows(ctx, uid, false) {
			denied = append(denied, policy.EnterpriseID)
		}
	}
	if store != nil {
		store.SetContextValue(key, denied)
	}
	return denied, nil
}

func AllowedOrgRequestCondition(ctx context.Context, uid int64, ownerColumn string) builder.Cond {
	denied, err := deniedEnterprises(ctx, uid)
	if err != nil {
		log.Error("deniedEnterprises: %v", err)
		return builder.Expr("1=0")
	}
	if len(denied) == 0 {
		return builder.NewCond()
	}
	return builder.NotIn(ownerColumn, builder.Select("org_id").From("enterprise_org").Where(builder.In("enterprise_id", denied)))
}

func AllowedEnterpriseRequestCondition(ctx context.Context, uid int64, enterpriseColumn string) builder.Cond {
	denied, err := deniedEnterprises(ctx, uid)
	if err != nil {
		log.Error("deniedEnterprises: %v", err)
		return builder.Expr("1=0")
	}
	if len(denied) == 0 {
		return builder.NewCond()
	}
	return builder.NotIn(enterpriseColumn, denied)
}

func AllowExternalCollaborators(ctx context.Context, enterpriseID int64) (bool, error) {
	policy, err := GetSecurityPolicy(ctx, enterpriseID)
	return err == nil && !policy.BlockExternalCollaborators, err
}

func AllowOrgDeparture(ctx context.Context, enterpriseID int64) (bool, error) {
	policy, err := GetSecurityPolicy(ctx, enterpriseID)
	return err == nil && !policy.BlockOrgDeparture, err
}

func blockedCollaboratorOrgs(uid int64) *builder.Builder {
	return builder.Select("org_id").From("enterprise_org").
		Where(builder.In("enterprise_id", builder.Select("enterprise_id").From("enterprise_security_policy").Where(builder.Eq{"block_external_collaborators": true}))).
		And(builder.NotIn("enterprise_id", builder.Select("enterprise_id").From("enterprise_member").Where(builder.Eq{"user_id": uid}))).
		And(builder.NotIn("org_id", builder.Select("org_id").From("org_user").Where(builder.Eq{"uid": uid})))
}

func AllowedCollaboratorOrgCondition(uid int64, ownerColumn string) builder.Cond {
	return builder.NotIn(ownerColumn, blockedCollaboratorOrgs(uid))
}

func AllowOrgCollaborator(ctx context.Context, orgID, uid int64) bool {
	if store := decisionStore(ctx); store != nil {
		if policy, ok := store.GetContextValue(orgPolicyKey{orgID}).(*SecurityPolicy); ok && !policy.BlockExternalCollaborators {
			return true
		}
	}
	blocked, err := db.GetEngine(ctx).Table("enterprise_org").Where("org_id = ?", orgID).In("org_id", blockedCollaboratorOrgs(uid)).Exist()
	if err != nil {
		log.Error("Check enterprise collaborator policy: %v", err)
		return false
	}
	return !blocked
}

func CheckOrgTransfer(ctx context.Context, enterpriseID, orgID int64) error {
	policy, err := GetSecurityPolicy(ctx, enterpriseID)
	if err != nil || !policy.BlockPublicRepos {
		return err
	}
	hasPublic, err := db.GetEngine(ctx).Table("repository").Where("owner_id = ? AND is_private = ?", orgID, false).Exist()
	if err != nil {
		return err
	}
	if hasPublic {
		return util.NewPermissionDeniedErrorf("enterprise requires private repositories")
	}
	return nil
}

func CheckRepoVisibility(ctx context.Context, ownerID int64, private bool) error {
	if private || ownerID <= 0 {
		return nil
	}
	policy, err := securityPolicyForOrg(ctx, ownerID)
	if err != nil {
		return err
	}
	if policy.BlockPublicRepos {
		return util.NewPermissionDeniedErrorf("enterprise requires private repositories")
	}
	return nil
}

func CheckExternalFork(ctx context.Context, sourceID, targetID int64) error {
	policy, err := securityPolicyForOrg(ctx, sourceID)
	if err != nil || !policy.BlockExternalForks {
		return err
	}
	target, err := GetByOrgID(ctx, targetID)
	if err != nil && !errors.Is(err, util.ErrNotExist) {
		return err
	}
	if target == nil || target.ID != policy.EnterpriseID {
		return util.NewPermissionDeniedErrorf("enterprise does not allow external forks of private repositories")
	}
	return nil
}
