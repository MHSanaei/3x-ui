package job

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	ldaputil "github.com/mhsanaei/3x-ui/v3/internal/util/ldap"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

var DefaultTruthyValues = []string{"true", "1", "yes", "on"}

// Share of the previous successful fetch a new one must still return to be
// trusted: a sudden collapse means a broken directory far more often than churn.
const ldapAutoDeleteMinRetainPercent = 50

type LdapSyncJob struct {
	settingService       service.SettingService
	inboundService       service.InboundService
	clientService        service.ClientService
	xrayService          service.XrayService
	lastTrustedFlagCount atomic.Int64
}

type ldapSyncSettings struct {
	cfg           ldaputil.Config
	inboundTags   []string
	autoCreate    bool
	defGB         int
	defExpiryDays int
	defLimitIP    int
}

func (j *LdapSyncJob) loadSettings() (ldapSyncSettings, error) {
	var (
		s   ldapSyncSettings
		err error
	)
	if s.cfg.Host, err = j.settingService.GetLdapHost(); err != nil {
		return s, fmt.Errorf("ldapHost: %w", err)
	}
	if s.cfg.Port, err = j.settingService.GetLdapPort(); err != nil {
		return s, fmt.Errorf("ldapPort: %w", err)
	}
	if s.cfg.UseTLS, err = j.settingService.GetLdapUseTLS(); err != nil {
		return s, fmt.Errorf("ldapUseTLS: %w", err)
	}
	if s.cfg.InsecureSkipVerify, err = j.settingService.GetLdapInsecureSkipVerify(); err != nil {
		return s, fmt.Errorf("ldapInsecureSkipVerify: %w", err)
	}
	if s.cfg.BindDN, err = j.settingService.GetLdapBindDN(); err != nil {
		return s, fmt.Errorf("ldapBindDN: %w", err)
	}
	if s.cfg.Password, err = j.settingService.GetLdapPassword(); err != nil {
		return s, fmt.Errorf("ldapPassword: %w", err)
	}
	if s.cfg.BaseDN, err = j.settingService.GetLdapBaseDN(); err != nil {
		return s, fmt.Errorf("ldapBaseDN: %w", err)
	}
	if s.cfg.UserFilter, err = j.settingService.GetLdapUserFilter(); err != nil {
		return s, fmt.Errorf("ldapUserFilter: %w", err)
	}
	if s.cfg.UserAttr, err = j.settingService.GetLdapUserAttr(); err != nil {
		return s, fmt.Errorf("ldapUserAttr: %w", err)
	}
	if s.cfg.FlagField, err = j.settingService.GetLdapFlagField(); err != nil {
		return s, fmt.Errorf("ldapFlagField: %w", err)
	}
	if s.cfg.FlagField == "" {
		if s.cfg.FlagField, err = j.settingService.GetLdapVlessField(); err != nil {
			return s, fmt.Errorf("ldapVlessField: %w", err)
		}
	}
	truthyRaw, err := j.settingService.GetLdapTruthyValues()
	if err != nil {
		return s, fmt.Errorf("ldapTruthyValues: %w", err)
	}
	s.cfg.TruthyVals = truthyValuesOrDefault(truthyRaw)
	if s.cfg.Invert, err = j.settingService.GetLdapInvertFlag(); err != nil {
		return s, fmt.Errorf("ldapInvertFlag: %w", err)
	}
	inboundTagsRaw, err := j.settingService.GetLdapInboundTags()
	if err != nil {
		return s, fmt.Errorf("ldapInboundTags: %w", err)
	}
	s.inboundTags = splitCsv(inboundTagsRaw)
	if s.autoCreate, err = j.settingService.GetLdapAutoCreate(); err != nil {
		return s, fmt.Errorf("ldapAutoCreate: %w", err)
	}
	if s.defGB, err = j.settingService.GetLdapDefaultTotalGB(); err != nil {
		return s, fmt.Errorf("ldapDefaultTotalGB: %w", err)
	}
	if s.defExpiryDays, err = j.settingService.GetLdapDefaultExpiryDays(); err != nil {
		return s, fmt.Errorf("ldapDefaultExpiryDays: %w", err)
	}
	if s.defLimitIP, err = j.settingService.GetLdapDefaultLimitIP(); err != nil {
		return s, fmt.Errorf("ldapDefaultLimitIP: %w", err)
	}
	return s, nil
}

func NewLdapSyncJob() *LdapSyncJob {
	return new(LdapSyncJob)
}

func (j *LdapSyncJob) Run() {
	logger.Info("LDAP sync job started")

	enabled, err := j.settingService.GetLdapEnable()
	if err != nil || !enabled {
		logger.Warning("LDAP disabled or failed to fetch flag")
		return
	}

	settings, err := j.loadSettings()
	if err != nil {
		logger.Warning("LDAP sync aborted, failed to load settings:", err)
		return
	}

	// --- LDAP fetch ---
	flags, err := ldaputil.FetchVlessFlags(settings.cfg)
	if err != nil {
		logger.Warning("LDAP fetch failed:", err)
		return
	}
	logger.Infof("Fetched %d LDAP flags", len(flags))

	// --- Load all inbounds and all clients once ---
	inbounds, err := j.inboundService.GetAllInbounds()
	if err != nil {
		logger.Warning("Failed to get inbounds:", err)
		return
	}

	allClients := map[string]*model.Client{}  // email -> client
	inboundMap := map[string]*model.Inbound{} // tag -> inbound
	for _, ib := range inbounds {
		inboundMap[ib.Tag] = ib
		clients, _ := j.inboundService.GetClients(ib)
		for i := range clients {
			allClients[clients[i].Email] = &clients[i]
		}
	}

	// --- Prepare batch operations ---
	resolvedInboundIds := make([]int, 0, len(settings.inboundTags))
	resolvedTags := make([]string, 0, len(settings.inboundTags))
	for _, tag := range settings.inboundTags {
		ib := inboundMap[tag]
		if ib == nil {
			logger.Warningf("LDAP inbound tag %s does not match any inbound", tag)
			continue
		}
		resolvedInboundIds = append(resolvedInboundIds, ib.Id)
		resolvedTags = append(resolvedTags, tag)
	}

	clientsToCreate := []model.Client{}
	var clientsToEnable, clientsToDisable []string

	for email, allowed := range flags {
		existing := allClients[email]
		if existing == nil {
			if allowed && settings.autoCreate {
				clientsToCreate = append(clientsToCreate, j.buildClient(email, settings.defGB, settings.defExpiryDays, settings.defLimitIP))
			}
			continue
		}
		if len(resolvedTags) == 0 {
			continue
		}
		if allowed && !existing.Enable {
			clientsToEnable = append(clientsToEnable, email)
		} else if !allowed && existing.Enable {
			clientsToDisable = append(clientsToDisable, email)
		}
	}

	j.createClients(clientsToCreate, resolvedInboundIds, resolvedTags)

	// --- Execute enable/disable batch ---
	j.batchSetEnable(clientsToEnable, true)
	j.batchSetEnable(clientsToDisable, false)

	// --- Auto delete clients not in LDAP ---
	autoDelete, err := j.settingService.GetLdapAutoDelete()
	if err != nil {
		logger.Warning("LDAP auto-delete skipped, failed to read ldapAutoDelete:", err)
		return
	}
	if autoDelete {
		if !j.autoDeleteSafeForFetch(len(flags)) {
			return
		}
		ldapEmailSet := map[string]struct{}{}
		for e := range flags {
			ldapEmailSet[e] = struct{}{}
		}
		for _, tag := range settings.inboundTags {
			j.deleteClientsNotInLDAP(tag, ldapEmailSet)
		}
	}
	j.lastTrustedFlagCount.Store(int64(len(flags)))
}

// An empty fetch can mean a renamed OU or lost read grant, not that every user is gone.
func (j *LdapSyncJob) autoDeleteSafeForFetch(fetched int) bool {
	if fetched == 0 {
		logger.Warning("LDAP auto-delete skipped: directory returned no usable users")
		return false
	}
	previous := j.lastTrustedFlagCount.Load()
	if previous > 0 && int64(fetched)*100 < previous*ldapAutoDeleteMinRetainPercent {
		logger.Warningf("LDAP auto-delete skipped: fetched %d users, previous trusted sync saw %d (below %d%% retention)",
			fetched, previous, ldapAutoDeleteMinRetainPercent)
		return false
	}
	return true
}

func truthyValuesOrDefault(s string) []string {
	if vals := splitCsv(s); len(vals) > 0 {
		return vals
	}
	return DefaultTruthyValues
}

func splitCsv(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		v := strings.TrimSpace(p)
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// buildClient creates a new client for auto-create; ClientService.Create fills per-protocol credentials
func (j *LdapSyncJob) buildClient(email string, defGB, defExpiryDays, defLimitIP int) model.Client {
	c := model.Client{
		Email:   email,
		Enable:  true,
		LimitIP: defLimitIP,
		TotalGB: int64(defGB) * 1024 * 1024 * 1024,
	}
	if defExpiryDays > 0 {
		c.ExpiryTime = time.Now().Add(time.Duration(defExpiryDays) * 24 * time.Hour).UnixMilli()
	}
	return c
}

// createClients adds each new LDAP client once, attached to every configured inbound
func (j *LdapSyncJob) createClients(newClients []model.Client, inboundIds []int, tags []string) {
	if len(newClients) == 0 || len(inboundIds) == 0 {
		return
	}
	tagList := strings.Join(tags, ",")
	created := 0
	restartNeeded := false
	for _, c := range newClients {
		nr, err := j.clientService.Create(&j.inboundService, &service.ClientCreatePayload{Client: c, InboundIds: inboundIds})
		// Read before the error check: a partly-applied create still committed
		// clients on the inbounds that succeeded, and those need the restart.
		if nr {
			restartNeeded = true
		}
		if err != nil {
			logger.Warningf("Failed to add client %s for tags %s: %v", c.Email, tagList, err)
			continue
		}
		created++
	}
	if restartNeeded {
		j.xrayService.SetToNeedRestart()
	}
	if created == 0 {
		return
	}
	logger.Infof("LDAP auto-create: %d clients for %s", created, tagList)
}

// withoutDepleted drops the clients the panel switched off itself: the directory
// flag grants an account, it does not waive a spent quota or a passed expiry.
func (j *LdapSyncJob) withoutDepleted(emails []string) []string {
	if len(emails) == 0 {
		return nil
	}
	depleted, err := j.inboundService.DepletedClientEmails(emails)
	if err != nil {
		logger.Warning("LDAP enable skipped, failed to look up depleted clients:", err)
		return nil
	}
	return slices.DeleteFunc(emails, func(email string) bool {
		_, hit := depleted[email]
		return hit
	})
}

// batchSetEnable takes the bulk path: per-user calls held each inbound's lock through
// its node push, so users sharing a hung node inbound queued one push timeout apiece.
func (j *LdapSyncJob) batchSetEnable(emails []string, enable bool) {
	if enable {
		emails = j.withoutDepleted(emails)
	}
	if len(emails) == 0 {
		return
	}
	result, needRestart, err := j.clientService.BulkSetEnable(&j.inboundService, emails, enable)
	if err != nil {
		logger.Warningf("Batch set enable=%v failed: %v", enable, err)
	}
	for _, skipped := range result.Skipped {
		logger.Warningf("Batch set enable failed for %s: %s", skipped.Email, skipped.Reason)
	}
	if result.Changed > 0 {
		logger.Infof("Batch set enable=%v for %d clients", enable, result.Changed)
	}
	if needRestart {
		j.xrayService.SetToNeedRestart()
	}
}

// deleteClientsNotInLDAP detaches clients not in LDAP, one bulk detach per inbound
func (j *LdapSyncJob) deleteClientsNotInLDAP(inboundTag string, ldapEmails map[string]struct{}) {
	inbounds, err := j.inboundService.GetAllInbounds()
	if err != nil {
		logger.Warning("Failed to get inbounds for deletion:", err)
		return
	}

	restartNeeded := false

	for _, ib := range inbounds {
		if ib.Tag != inboundTag {
			continue
		}
		clients, err := j.inboundService.GetClients(ib)
		if err != nil {
			logger.Warningf("Failed to get clients for inbound %s: %v", ib.Tag, err)
			continue
		}

		// Collect clients for deletion
		toDelete := []model.Client{}
		for _, c := range clients {
			if _, ok := ldapEmails[c.Email]; !ok {
				toDelete = append(toDelete, c)
			}
		}

		if len(toDelete) == 0 {
			continue
		}

		emails := make([]string, len(toDelete))
		for i, c := range toDelete {
			emails[i] = c.Email
		}
		result, nr, err := j.clientService.BulkDetach(&j.inboundService, emails, []int{ib.Id})
		if err != nil {
			logger.Warningf("Failed to delete clients from inbound id=%d(tag=%s): %v", ib.Id, ib.Tag, err)
			continue
		}
		for _, msg := range result.Errors {
			logger.Warningf("Failed to delete client from inbound id=%d(tag=%s): %s", ib.Id, ib.Tag, msg)
		}
		for _, email := range result.Detached {
			logger.Infof("Deleted client %s from inbound id=%d(tag=%s)", email, ib.Id, ib.Tag)
		}
		if nr {
			restartNeeded = true
		}
	}

	if restartNeeded {
		j.xrayService.SetToNeedRestart()
		logger.Info("Xray restart scheduled after batch deletion")
	}
}
