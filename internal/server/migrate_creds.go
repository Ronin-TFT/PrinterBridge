package server

import (
	"time"

	bolt "go.etcd.io/bbolt"
)

var keyCredMigration = []byte("cred_migration")

// migrateCredentials 把旧版“设置”中的 SNMP community / SNMPv3 账号迁移为一个凭据和一条默认绑定
// （在加载主密钥后、与启动初始化同一个写事务中执行；可重复执行）：
//  1. 用旧的 AAD 解密设置中的密钥字段；
//  2. 以 AAD "cred/<id>/<字段>" 重新加密为默认 SNMP 凭据，并添加默认绑定；
//  3. 删除设置中的旧字段，记录迁移版本。
//
// 迁移不替管理员确认设备身份：非公开 community 只发给能匿名核对序列号、或管理员逐台确认过的设备；
// SNMPv3 在首次轮询时记录引擎 ID，等待管理员批准。这些设备会出现在“凭据”页的待批准列表中。
func (a *App) migrateCredentials(tx *bolt.Tx, now time.Time) error {
	if tx.Bucket(bMeta).Get(keyCredMigration) != nil {
		return nil
	}
	var s Settings
	if err := getJSON(tx, bSettings, "main", &s); err != nil {
		return err
	}
	community, err := a.sec.Open(s.CommunityEnc, "settings/community")
	if err != nil {
		return err
	}
	authPass, err := a.sec.Open(s.V3AuthPassEnc, "settings/v3_auth_pass")
	if err != nil {
		return err
	}
	privPass, err := a.sec.Open(s.V3PrivPassEnc, "settings/v3_priv_pass")
	if err != nil {
		return err
	}
	var c *Credential
	switch {
	case s.SNMPVersion == "3" && s.V3User != "":
		c = &Credential{ID: newID("cred"), Name: "默认 SNMPv3", Kind: CredSNMPv3, Username: s.V3User,
			AuthProto: s.V3Auth, PrivProto: s.V3Priv}
		if authPass == "" {
			c.AuthProto = ""
		}
		if privPass == "" || c.AuthProto == "" {
			c.PrivProto = ""
		}
	case community != "":
		ver := s.SNMPVersion
		if ver != "1" {
			ver = "2c"
		}
		c = &Credential{ID: newID("cred"), Name: "默认 community", Kind: CredSNMPv2c, SNMPVersion: ver,
			PublicRead: community == "public"}
	}
	if c != nil {
		c.Enabled, c.Revision, c.CreatedAt, c.UpdatedAt = true, 1, now, now
		c.Sealed = map[string]string{}
		seal := func(field, v string) error {
			if v == "" {
				return nil
			}
			enc, err := a.sec.Seal(v, credAAD(c.ID, field))
			c.Sealed[field] = enc
			return err
		}
		if c.Kind == CredSNMPv2c {
			err = seal("community", community)
		} else {
			if c.AuthProto != "" {
				err = seal("auth_pass", authPass)
			}
			if err == nil && c.PrivProto != "" {
				err = seal("priv_pass", privPass)
			}
		}
		if err != nil {
			return err
		}
		if err := putJSON(tx, bCreds, c.ID, c); err != nil {
			return err
		}
		b := Binding{ID: newID("bind"), Protocol: ProtoSNMP, Selector: SelDefault, CredentialID: c.ID,
			Enabled: true, Revision: 1, CreatedAt: now, UpdatedAt: now}
		if err := putJSON(tx, bBindings, b.ID, b); err != nil {
			return err
		}
		if err := bumpBindingsRev(tx); err != nil {
			return err
		}
		detail := "设置中的 SNMP 账号已迁移为凭据「" + c.Name + "」和默认绑定"
		if c.NeedsIdentity() {
			detail += "；发送前需核对设备身份：能匿名读到序列号的设备自动核对，其他设备需管理员在详情页确认"
		}
		if err := addAudit(tx, now, "system", "credential.migrate", c.ID, detail); err != nil {
			return err
		}
	}
	s.CommunityEnc, s.V3User, s.V3Auth, s.V3AuthPassEnc, s.V3Priv, s.V3PrivPassEnc, s.SNMPVersion = "", "", "", "", "", "", ""
	s.Revision++
	if err := putJSON(tx, bSettings, "main", s); err != nil {
		return err
	}
	return tx.Bucket(bMeta).Put(keyCredMigration, []byte("1"))
}
