import * as React from 'react';

import {Query} from '../query';

// Test fixture, not used by the app. It lives outside a *.test.tsx file so Jest compiles it with the
// React Compiler like app code (see jest.config.js). The compiler memoizes this page's <Query>
// element, so <Query> only sees a query-only navigation if it subscribes to history itself (#31076).
export const QueryRoutePage = () => <Query>{q => <span data-testid='role'>{q.get('editRole') || 'none'}</span>}</Query>;
