package manager

import (
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"

	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/typed"
)

// v1 controllers read OwnedResourceController.Registry as a *typed.Registry
// and pass it on as one; these compile only while that holds.
var (
	_ *typed.Registry = (&OwnedResourceController{}).Registry
	_                 = func(r *typed.Registry) *OwnedResourceController {
		return NewOwnedResourceController(logr.Discard(), "", schema.GroupVersionResource{}, queue.NewQueueOperationsCtx(), r, record.NewBroadcaster(), nil)
	}
)
