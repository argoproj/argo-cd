import {SortOption} from '../../../shared/components/paginate/paginate';
import * as models from '../../../shared/models';

// One collator for every comparison: localeCompare with locale options sets up collation on each call, which made
// sorting a few thousand application names take tens of milliseconds on every list update.
const nameCollator = new Intl.Collator(undefined, {numeric: true});

// '' for applications that have never synced, so they sort together instead of comparing as undefined.
const syncFinishedAt = (app: models.Application) => app.status.operationState?.finishedAt || '';

// Module-level, so Paginate's memoized sort isn't invalidated by a new array on every render.
export const APPLICATION_SORT_OPTIONS: SortOption<models.Application>[] = [
    {
        title: 'Name',
        compare: (a, b) => nameCollator.compare(a.metadata.name, b.metadata.name)
    },
    {
        title: 'Created At',
        compare: (b, a) => a.metadata.creationTimestamp.localeCompare(b.metadata.creationTimestamp)
    },
    {
        title: 'Synchronized',
        compare: (b, a) => syncFinishedAt(a).localeCompare(syncFinishedAt(b))
    }
];
