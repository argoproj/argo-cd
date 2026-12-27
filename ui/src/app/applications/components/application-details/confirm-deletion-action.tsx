import {NotificationType} from 'argo-ui';
import * as React from 'react';
import {ErrorNotification} from '../../../shared/components';
import {ContextApis} from '../../../shared/context';
import * as appModels from '../../../shared/models';
import {services} from '../../../shared/services';

// Asks for confirmation, then sets the deletion-confirmed annotation so that the controller goes ahead with
// resources that require it. The app passed in is not modified, so a failed update can be retried.
export const confirmDeletion = async (app: appModels.Application, title: string, message: string, appContext: ContextApis) => {
    const confirmed = await appContext.popup.confirm(title, message);
    if (!confirmed) {
        return;
    }
    const updated = {
        ...app,
        metadata: {...app.metadata, annotations: {...app.metadata.annotations, [appModels.AppDeletionConfirmedAnnotation]: new Date().toISOString()}}
    };
    try {
        // Only the annotation needs to be persisted. Validating the spec here would require
        // regenerating manifests, which fails when the source directory no longer exists
        // (e.g. after the ApplicationSet stopped generating the Application).
        await services.applications.update(updated, {validate: false});
    } catch (e) {
        appContext.notifications.show({
            content: <ErrorNotification title={`Unable to ${title.toLowerCase()}`} e={e} />,
            type: NotificationType.Error
        });
    }
};
