package raft

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

type deleteTemplate struct {
	ID string    `json:"id"`
	At time.Time `json:"at"`
}

type secretsChange struct {
	Name    string                       `json:"name"`
	Service string                       `json:"service"`
	Secrets map[string]types.SecretScope `json:"secrets,omitempty"`
	Forget  []string                     `json:"forget,omitempty"`
}

func declaresOwnSecrets(t types.WorkloadTemplate) bool {
	var declared []types.ServiceSecret
	switch {
	case t.Container != nil:
		declared = t.Container.Secrets
	case t.Stack != nil:
		declared = t.Stack.Secrets
	}
	for _, s := range declared {
		if s.EffectiveScope() == types.SecretScopeWorkload {
			return true
		}
	}
	return false
}

func (f *fsm) definitionNamed(name string) bool {
	for _, t := range f.state.Templates {
		if t.Name == name {
			return true
		}
	}
	return false
}

// applyLifetime applies the Deleted items and secret record commands. The
// caller holds the state lock. Times come from the command, never the clock,
// so every node reaches the same state.
func (f *fsm) applyLifetime(cmd command) error {
	if f.state.DeletedItems == nil {
		f.state.DeletedItems = map[string]types.DeletedItem{}
	}
	if f.state.SecretRecords == nil {
		f.state.SecretRecords = map[string]types.SecretRecord{}
	}
	switch cmd.Type {
	case cmdDeleteTemplate:
		var p deleteTemplate
		if err := json.Unmarshal(cmd.Data, &p); err != nil {
			return err
		}
		t, ok := f.state.Templates[p.ID]
		if !ok {
			return nil
		}
		delete(f.state.Templates, p.ID)
		f.state.DeletedItems[t.Name] = types.DeletedItem{Name: t.Name, Template: &t, DeletedAt: p.At}

	case cmdAddDeletedItem:
		var item types.DeletedItem
		if err := json.Unmarshal(cmd.Data, &item); err != nil {
			return err
		}
		if _, ok := f.state.DeletedItems[item.Name]; !ok && !f.definitionNamed(item.Name) {
			f.state.DeletedItems[item.Name] = item
		}

	case cmdSchedulePurge:
		var p types.DeletedItem
		if err := json.Unmarshal(cmd.Data, &p); err != nil {
			return err
		}
		item, ok := f.state.DeletedItems[p.Name]
		if !ok {
			return fmt.Errorf("%q is not in Deleted items", p.Name)
		}
		if item.PurgeAt.IsZero() {
			item.PurgeAt = p.PurgeAt
			f.state.DeletedItems[p.Name] = item
		}

	case cmdRestoreDeletedItem, cmdPurgeDeletedItem, cmdRemoveSecretRecord:
		var name string
		if err := json.Unmarshal(cmd.Data, &name); err != nil {
			return err
		}
		if cmd.Type == cmdRemoveSecretRecord {
			delete(f.state.SecretRecords, name)
			return nil
		}
		item, ok := f.state.DeletedItems[name]
		if !ok {
			return fmt.Errorf("%q is not in Deleted items", name)
		}
		delete(f.state.DeletedItems, name)
		if cmd.Type == cmdPurgeDeletedItem {
			delete(f.state.SecretRecords, name)
		} else if item.Template != nil {
			if f.state.Templates == nil {
				f.state.Templates = map[string]types.WorkloadTemplate{}
			}
			f.state.Templates[item.Template.ID] = *item.Template
		}

	case cmdRecordSecrets, cmdForgetSecrets:
		var p secretsChange
		if err := json.Unmarshal(cmd.Data, &p); err != nil {
			return err
		}
		record := f.state.SecretRecords[p.Name]
		if record.Services == nil {
			record = types.SecretRecord{Name: p.Name, Services: map[string]map[string]types.SecretScope{}}
		}
		if record.Services[p.Service] == nil {
			record.Services[p.Service] = map[string]types.SecretScope{}
		}
		for name, scope := range p.Secrets {
			record.Services[p.Service][name] = scope
		}
		for _, name := range p.Forget {
			delete(record.Services[p.Service], name)
		}
		f.state.SecretRecords[p.Name] = record
	}
	return nil
}
