// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package subscriberlist

import (
	"context"

	"github.com/yousysadmin/mailyard/internal/core/store"
	submodel "github.com/yousysadmin/mailyard/internal/models/subscriber"
)

// Why a campaign may not mail somebody, as Consent answers it.
const (
	RefusedNotSubscribed = "subscriber missing or no longer subscribed"
	RefusedOptedOut      = "opted out of the list"
)

// Consent reports whether a campaign sent to listID may still mail the
// subscriber: they exist, are subscribed and have not opted out of the
// list. refused is empty when it may, and says why otherwise.
//
// The ONE rule for the campaign runner and for a retry of campaign mail.
// An opt-out writes no suppression, so nothing else stops either.
func Consent(ctx context.Context, st *store.Store, projID, listID, subscriberID string) (sub *submodel.Subscriber, refused string, err error) {
	sub, err = st.Subscriber.Get(ctx, projID, subscriberID)
	if err != nil {
		return nil, "", err
	}

	if sub == nil || sub.Status != submodel.StatusSubscribed {
		return sub, RefusedNotSubscribed, nil
	}

	optedOut, err := st.SubscriberList.IsOptedOut(ctx, projID, listID, sub.ID)
	if err != nil {
		return nil, "", err
	}

	if optedOut {
		return sub, RefusedOptedOut, nil
	}

	return sub, "", nil
}
