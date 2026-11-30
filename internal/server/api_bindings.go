package server

import (
	"net/http"
	"sort"

	bolt "go.etcd.io/bbolt"
)

func bindingView(tx *bolt.Tx, b Binding) map[string]any {
	v := map[string]any{
		"id": b.ID, "protocol": b.Protocol, "selector": b.Selector, "printer_id": b.PrinterID, "cidr": b.CIDR,
		"vendor": b.Vendor, "credential_id": b.CredentialID, "deny": b.Deny, "enabled": b.Enabled,
		"revision": b.Revision, "updated_at": b.UpdatedAt,
	}
	if b.PrinterID != "" {
		var p PrinterRecord
		if getJSON(tx, bPrinters, b.PrinterID, &p) == nil {
			v["printer_name"] = printerLabel(&p)
		}
	}
	if b.CredentialID != "" {
		var c Credential
		if getJSON(tx, bCreds, b.CredentialID, &c) == nil {
			v["credential_name"] = c.Name
		}
	}
	return v
}

func printerLabel(p *PrinterRecord) string { return p.Name() }

type bindingReq struct {
	Revision     uint64 `json:"revision"`
	Protocol     string `json:"protocol"`
	Selector     string `json:"selector"`
	PrinterID    string `json:"printer_id"`
	CIDR         string `json:"cidr"`
	Vendor       string `json:"vendor"`
	CredentialID string `json:"credential_id"`
	Deny         bool   `json:"deny"`
	Enabled      *bool  `json:"enabled"`
}

func (a *App) hBindings(w http.ResponseWriter, r *http.Request) error {
	var out []map[string]any
	var rev uint64
	err := a.st.View(func(tx *bolt.Tx) error {
		bs, err := listJSON[Binding](tx, bBindings)
		order := map[string]int{SelPrinter: 0, SelCIDR: 1, SelDefault: 2}
		sort.Slice(bs, func(i, j int) bool {
			if bs[i].Protocol != bs[j].Protocol {
				return bs[i].Protocol < bs[j].Protocol
			}
			if order[bs[i].Selector] != order[bs[j].Selector] {
				return order[bs[i].Selector] < order[bs[j].Selector]
			}
			return bs[i].selectorKey() < bs[j].selectorKey()
		})
		for _, b := range bs {
			out = append(out, bindingView(tx, b))
		}
		rev = bindingsRev(tx)
		return err
	})
	if err == nil {
		writeData(w, 200, map[string]any{"bindings": out, "bindings_rev": rev})
	}
	return err
}

func bindingDetail(b *Binding) string {
	s := b.Protocol + " " + b.selectorKey()
	if b.Vendor != "" {
		s += " 品牌=" + b.Vendor
	}
	if b.Deny {
		return s + " → 不使用凭据"
	}
	return s + " → " + b.CredentialID
}

func (a *App) hCreateBinding(w http.ResponseWriter, r *http.Request) error {
	var req bindingReq
	if err := decode(r, &req); err != nil {
		return err
	}
	actor, now := actorOf(who(r)), a.now()
	b := Binding{ID: newID("bind"), Protocol: req.Protocol, Selector: req.Selector, PrinterID: req.PrinterID, CIDR: req.CIDR,
		Vendor: req.Vendor, CredentialID: req.CredentialID, Deny: req.Deny, Enabled: req.Enabled == nil || *req.Enabled,
		Revision: 1, CreatedAt: now, UpdatedAt: now}
	var view map[string]any
	pr, err := a.policyWrite(func(tx *bolt.Tx) error {
		if err := validateBinding(tx, &b); err != nil {
			return err
		}
		if err := putJSON(tx, bBindings, b.ID, b); err != nil {
			return err
		}
		if err := bumpBindingsRev(tx); err != nil {
			return err
		}
		view = bindingView(tx, b)
		return addAudit(tx, now, actor, "binding.create", b.ID, bindingDetail(&b))
	})
	if err != nil {
		return err
	}
	writeData(w, 201, map[string]any{"binding": view, "policy": pr})
	return nil
}

func (a *App) hPatchBinding(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var req bindingReq
	if err := decode(r, &req); err != nil {
		return err
	}
	actor, now := actorOf(who(r)), a.now()
	var view map[string]any
	pr, err := a.policyWrite(func(tx *bolt.Tx) error {
		var b Binding
		if err := getJSON(tx, bBindings, id, &b); err != nil {
			return err
		}
		if b.Revision != req.Revision {
			return ErrConflict
		}
		b.Protocol, b.Selector, b.PrinterID, b.CIDR, b.Vendor, b.CredentialID, b.Deny =
			req.Protocol, req.Selector, req.PrinterID, req.CIDR, req.Vendor, req.CredentialID, req.Deny
		if req.Enabled != nil {
			b.Enabled = *req.Enabled
		}
		if err := validateBinding(tx, &b); err != nil {
			return err
		}
		b.Revision++
		b.UpdatedAt = now
		if err := putJSON(tx, bBindings, b.ID, b); err != nil {
			return err
		}
		if err := bumpBindingsRev(tx); err != nil {
			return err
		}
		view = bindingView(tx, b)
		return addAudit(tx, now, actor, "binding.update", b.ID, bindingDetail(&b))
	})
	if err != nil {
		return err
	}
	writeData(w, 200, map[string]any{"binding": view, "policy": pr})
	return nil
}

func (a *App) hDeleteBinding(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	rev, err := queryUint(r, "revision")
	if err != nil {
		return err
	}
	actor, now := actorOf(who(r)), a.now()
	pr, err := a.policyWrite(func(tx *bolt.Tx) error {
		var b Binding
		if err := getJSON(tx, bBindings, id, &b); err != nil {
			return err
		}
		if b.Revision != rev {
			return ErrConflict
		}
		if err := del(tx, bBindings, id); err != nil {
			return err
		}
		if err := bumpBindingsRev(tx); err != nil {
			return err
		}
		return addAudit(tx, now, actor, "binding.delete", id, bindingDetail(&b))
	})
	if err != nil {
		return err
	}
	writeData(w, 200, map[string]any{"policy": pr})
	return nil
}
