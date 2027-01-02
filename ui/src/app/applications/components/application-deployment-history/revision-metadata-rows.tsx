import {useQuery} from '@tanstack/react-query';
import * as React from 'react';
import {Timestamp, ValidatedLink} from '../../../shared/components';
import {ApplicationSource} from '../../../shared/models';
import {applicationQueries} from '../../../shared/queries';
import {loadFailed, loading} from '../../../shared/query-client';

export const RevisionMetadataRows = (props: {applicationName: string; applicationNamespace: string; source: ApplicationSource; index: number; versionId: number | null}) => {
    const isOci = !!props?.source?.repoURL?.startsWith('oci://');
    const isChart = !isOci && !!props?.source?.chart;
    const args = [props.applicationName, props.applicationNamespace, props.source?.targetRevision, props.index, props.versionId] as const;
    const oci = useQuery({...applicationQueries.ociMetadata(...args), enabled: isOci});
    const chart = useQuery({...applicationQueries.chartDetails(...args, props.source?.repoURL, props.source?.chart), enabled: isChart});
    const git = useQuery({...applicationQueries.revisionMetadata(...args), enabled: !isOci && !isChart});
    const query = isOci ? oci : isChart ? chart : git;
    if (query.isError && query.data === undefined) {
        return loadFailed(query.refetch);
    }
    if (query.data === undefined) {
        return loading;
    }
    if (isOci) {
        const m = oci.data;
        return (
            <div>
                {m.description && (
                    <div className='row'>
                        <div className='columns small-3'>Description:</div>
                        <div className='columns small-9'>{m.description}</div>
                    </div>
                )}
                {m.authors && m.authors.length > 0 && (
                    <div className='row'>
                        <div className='columns small-3'>Maintainers:</div>
                        <div className='columns small-9'>{m.authors}</div>
                    </div>
                )}
            </div>
        );
    }
    if (isChart) {
        const m = chart.data;
        return (
            <div>
                <div className='row'>
                    <div className='columns small-3'>Helm Chart:</div>
                    <div className='columns small-9'>
                        {props.source.chart}&nbsp;
                        {m.home && (
                            <ValidatedLink
                                url={m.home}
                                target='_blank'
                                rel='noopener noreferrer'
                                title={m.home}
                                onClick={e => {
                                    e.stopPropagation();
                                }}>
                                <i className='fa fa-external-link-alt' />
                            </ValidatedLink>
                        )}
                    </div>
                </div>
                {m.description && (
                    <div className='row'>
                        <div className='columns small-3'>Description:</div>
                        <div className='columns small-9'>{m.description}</div>
                    </div>
                )}
                {m.maintainers && m.maintainers.length > 0 && (
                    <div className='row'>
                        <div className='columns small-3'>Maintainers:</div>
                        <div className='columns small-9'>{m.maintainers.join(', ')}</div>
                    </div>
                )}
            </div>
        );
    }
    const m = git.data;
    return (
        <div>
            <div className='row'>
                <div className='columns small-3'>Authored by</div>
                <div className='columns small-9'>
                    {m.author || 'unknown'}
                    <br />
                    {m.date && <Timestamp date={m.date} />}
                </div>
            </div>
            {m.message && (
                <div className='row'>
                    <div className='columns small-3' />
                    <div className='columns small-9'>{m.message?.split('\n')[0].slice(0, 64)}</div>
                </div>
            )}
            <div className='row'>
                <div className='columns small-3'>GPG signature</div>
                <div className='columns small-9'>{m.signatureInfo || '-'}</div>
            </div>
        </div>
    );
};
