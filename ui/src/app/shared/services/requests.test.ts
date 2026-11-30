import {posix} from 'path';

import requests from './requests';

afterEach(() => {
    requests.setBaseHRef('/');
});

// toAbsURL used to be path.join(baseHRef, val) via the `path` browser polyfill. These are the base
// hrefs the server writes (`/` or `/<rootpath>/`) and the paths the UI passes.
const BASES = ['/', '//', '/argo-cd/', '/argo-cd', '/a/b/'];
const PATHS = ['/api/v1', '/api/version', '/login', '/auth/logout', 'api/v1'];

test.each(BASES.flatMap(base => PATHS.map(val => [base, val])))('toAbsURL(%s + %s) matches path.join', (base, val) => {
    requests.setBaseHRef(base);
    expect(requests.toAbsURL(val)).toBe(posix.join(base, val));
});

test('toAbsURL prefixes the root path', () => {
    requests.setBaseHRef('/argo-cd/');
    expect(requests.toAbsURL('/api/v1')).toBe('/argo-cd/api/v1');
    requests.setBaseHRef('/');
    expect(requests.toAbsURL('/login')).toBe('/login');
});
