/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"encoding/json"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// statusRecord is what recordCreated saves: status.<nameField> = name and
// status.clusterUID, and clears the status fields in clear (ledgers that were
// written for another object and must go with the old record).
type statusRecord struct {
	nameField  string
	name       string
	clusterUID string
	clear      []string
}

func (s statusRecord) patch(resourceVersion string) ([]byte, error) {
	status := map[string]any{s.nameField: s.name, "clusterUID": s.clusterUID}
	for _, f := range s.clear {
		status[f] = nil
	}
	return json.Marshal(map[string]any{
		// The precondition: a status computed from a stale copy must not
		// overwrite a newer one (see saveStatus), and only a patch of the
		// current object makes it right to give obj the new resourceVersion.
		"metadata": map[string]any{"resourceVersion": resourceVersion},
		"status":   status,
	})
}

// recordedIn reports whether obj's status already holds the record.
func (s statusRecord) recordedIn(obj client.Object) (bool, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return false, err
	}
	var doc struct {
		Status map[string]any `json:"status"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false, err
	}
	return doc.Status[s.nameField] == s.name && doc.Status["clusterUID"] == s.clusterUID, nil
}

// recordCreated saves the record of the PostgreSQL object pgop just created
// for obj right away, before anything else can fail. The marker comment
// never grants ownership on its own (decideOwnership): if the record were
// only saved with the rest of the status at the end of the reconcile, and
// that write failed, the next reconcile would find an object it did not
// record and leave it alone (DatabaseNotManaged, RoleNotManaged).
//
// The patch carries obj's resourceVersion as a precondition. When it
// applies, obj gets the new resourceVersion (the server now holds obj's
// status plus the record). When obj is stale, the object is read uncached
// from reader and, unless it already holds the record, patched with its own
// resourceVersion; obj keeps its old resourceVersion, so the status write at
// the end of the reconcile conflicts as it would have and is retried from a
// fresh copy. obj's status is left as it is, so status not saved yet stays.
func recordCreated(ctx context.Context, w client.SubResourceWriter, reader client.Reader, obj client.Object, rec statusRecord) error {
	err := patchRecord(ctx, w, obj, rec, true)
	if err == nil || !apierrors.IsConflict(err) || reader == nil {
		return wrapRecordErr(rec, err)
	}
	fresh, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("cannot copy %T", obj)
	}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(obj), fresh); err != nil {
		return wrapRecordErr(rec, err)
	}
	if done, err := rec.recordedIn(fresh); err != nil || done {
		return wrapRecordErr(rec, err)
	}
	return wrapRecordErr(rec, patchRecord(ctx, w, fresh, rec, false))
}

// patchRecord patches rec into obj's status with obj's resourceVersion as the
// precondition; with keepVersion, obj takes the resourceVersion the patch
// produced.
func patchRecord(ctx context.Context, w client.SubResourceWriter, obj client.Object, rec statusRecord, keepVersion bool) error {
	patch, err := rec.patch(obj.GetResourceVersion())
	if err != nil {
		return err
	}
	cp, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("cannot copy %T", obj)
	}
	if err := w.Patch(ctx, cp, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return err
	}
	if keepVersion {
		obj.SetResourceVersion(cp.GetResourceVersion())
	}
	return nil
}

func wrapRecordErr(rec statusRecord, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("failed to record %s %s in the status: %w", rec.nameField, rec.name, err)
}
