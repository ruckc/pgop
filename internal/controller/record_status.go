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

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// recordCreated saves status.<nameField> and status.clusterUID of obj right
// after pgop created (or adopted) its PostgreSQL object, before anything else
// can fail. The marker comment never grants ownership on its own
// (decideOwnership): if this record were only saved with the rest of the
// status at the end of the reconcile, and that write failed, the next
// reconcile would find an object it did not record and leave it alone
// (DatabaseNotManaged, RoleNotManaged). A merge patch of just these fields
// does not conflict with other writers. obj itself is left as it is, apart
// from its resourceVersion, so status it holds that is not saved yet stays.
func recordCreated(ctx context.Context, w client.SubResourceWriter, obj client.Object, nameField, name, clusterUID string) error {
	patch, err := json.Marshal(map[string]any{"status": map[string]string{nameField: name, "clusterUID": clusterUID}})
	if err != nil {
		return err
	}
	cp, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("cannot copy %T", obj)
	}
	if err := w.Patch(ctx, cp, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("failed to record %s %s in the status: %w", nameField, name, err)
	}
	obj.SetResourceVersion(cp.GetResourceVersion())
	return nil
}
