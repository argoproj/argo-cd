import type {ResourceResult} from '../../../shared/models';

export function formatSyncResultMessage(resource: Pick<ResourceResult, 'group' | 'kind' | 'name'> & {message?: string}): string {
    const resourcePrefix = `${resource.kind.toLowerCase()}${resource.group ? `.${resource.group}` : ''}/${resource.name} `;
    let message = resource.message ?? '';
    const reconciledPrefix = `${resourcePrefix}reconciled`;

    // Kubectl can concatenate the reconciliation output with the final apply result.
    while (message.startsWith(reconciledPrefix + resourcePrefix)) {
        message = message.slice(reconciledPrefix.length);
    }

    if (message.startsWith(resourcePrefix)) {
        return message.slice(resourcePrefix.length);
    }

    const warningPrefix = `warning: ${resourcePrefix}`;
    return message.startsWith(warningPrefix) ? `warning: ${message.slice(warningPrefix.length)}` : message;
}
