import {SortOption} from '../../../shared/components/paginate/paginate';
import * as models from '../../../shared/models';

// One collator for every comparison: localeCompare with options builds a new collator per call, which made
// sorting 2,000 apps take hundreds of milliseconds.
const appNameCollator = new Intl.Collator(undefined, {numeric: true});

// Fields that may be missing compare as '', so the comparator never returns undefined (which sorts treat as "equal"
// in one argument order but not the other). '' sorts as the oldest: applications that never synced go last.
const createdAt = (app: models.Application) => app.metadata.creationTimestamp || '';
const syncFinishedAt = (app: models.Application) => app.status.operationState?.finishedAt || '';

// Module-level so that Paginate's memoized sort sees the same array on every render. An inline array is a new
// value each time, which re-sorted every app on every render (each keystroke in search, each watch event).
export const APP_SORT_OPTIONS: SortOption<models.Application>[] = [
    {title: 'Name', compare: (a, b) => appNameCollator.compare(a.metadata.name, b.metadata.name)},
    {title: 'Created At', compare: (b, a) => createdAt(a).localeCompare(createdAt(b))},
    {title: 'Synchronized', compare: (b, a) => syncFinishedAt(a).localeCompare(syncFinishedAt(b))}
];
