import globals from 'globals';
import pluginJs from '@eslint/js';
import tseslint from 'typescript-eslint';
import reactX from 'eslint-plugin-react-x';
import reactHooks from 'eslint-plugin-react-hooks';
import pluginReactConfig from 'eslint-plugin-react/configs/recommended.js';
import eslintPluginPrettierRecommended from 'eslint-plugin-prettier/recommended';

export default [
    {languageOptions: {globals: globals.browser}},
    pluginJs.configs.recommended,
    ...tseslint.configs.recommended,
    {
        rules: {
            '@typescript-eslint/no-explicit-any': 'off',
            // `ban-types` and `no-var-requires` were renamed/split in typescript-eslint v8.
            '@typescript-eslint/no-empty-object-type': 'off',
            '@typescript-eslint/no-require-imports': 'off',
            '@typescript-eslint/no-restricted-imports': [
                'error',
                {
                    paths: [
                        {
                            name: 'monaco-editor',
                            message:
                                'A value import of monaco-editor pulls the ~19MB editor into the entry chunk. Use `import type` or render the MonacoEditor component, which loads it lazily.',
                            allowTypeImports: true
                        }
                    ]
                }
            ]
        }
    },
    {
        // A cast that changes nothing today can hide a mismatch when the type under it changes.
        files: ['src/app/**/*.{ts,tsx}'],
        languageOptions: {parserOptions: {projectService: true, tsconfigRootDir: import.meta.dirname}},
        rules: {'@typescript-eslint/no-unnecessary-type-assertion': 'error'}
    },
    {
        // New code fetches with useQuery (shared/queries.ts) instead of argo-ui's DataLoader.
        rules: {
            'no-restricted-imports': [
                'error',
                {
                    paths: [{name: 'argo-ui', importNames: ['DataLoader'], message: 'Use useQuery with an entry from shared/queries.ts.'}],
                    patterns: [{group: ['**/shared/components'], importNames: ['DataLoader'], message: 'Use useQuery with an entry from shared/queries.ts.'}]
                }
            ]
        }
    },
    {
        // Existing DataLoader users, to be migrated. Don't add to this list.
        files: [
            'src/app/applications/components/application-create-panel/application-create-panel.tsx',
            'src/app/applications/components/application-create-panel/create-panel-source-type-parameters.tsx',
            'src/app/applications/components/application-create-panel/source-panel.tsx',
            'src/app/applications/components/application-deployment-history/application-deployment-history-details.tsx',
            'src/app/applications/components/application-deployment-history/revision-metadata-rows.tsx',
            'src/app/applications/components/application-details/application-details-app-dropdown.tsx',
            'src/app/applications/components/application-details/application-details.tsx',
            'src/app/applications/components/application-node-info/application-node-info.tsx',
            'src/app/applications/components/application-parameters/application-parameters.tsx',
            'src/app/applications/components/application-parameters/source-panel.tsx',
            'src/app/applications/components/application-pod-view/pod-view.tsx',
            'src/app/applications/components/application-status-panel/application-status-panel.tsx',
            'src/app/applications/components/application-status-panel/revision-metadata-panel.tsx',
            'src/app/applications/components/application-summary/application-summary.tsx',
            'src/app/applications/components/applications-list/application-sets-list.tsx',
            'src/app/applications/components/applications-list/applications-list.tsx',
            'src/app/applications/components/applications-list/applications-table.tsx',
            'src/app/applications/components/applications-list/applications-tiles.tsx',
            'src/app/applications/components/pod-logs-viewer/pod-logs-viewer.tsx',
            'src/app/applications/components/resource-details/resource-details.tsx',
            'src/app/applications/components/utils.tsx',
            'src/app/resources/components/resources-list/resources-details-panel.tsx',
            'src/app/resources/components/resources-list/resources-list.tsx',
            'src/app/shared/components/index.ts'
        ],
        rules: {'no-restricted-imports': 'off'}
    },
    {
        ...reactX.configs.recommended,
        rules: {
            // ...reactX.configs.strict.rules,
            'react-x/no-class-component': 'error'
        }
    },
    {
        settings: {
            react: {
                version: 'detect'
            }
        },
        ...pluginReactConfig,
        rules: {
            // TODO: Re-enable these rules that were disabled by mistake
            // ...pluginReactConfig.rules,
            'react/display-name': 'off',
            'react/no-string-refs': 'off',
            'react/prefer-stateless-function': 'error',
            'react/jsx-no-useless-fragment': ['error', {allowExpressions: true}]
        }
    },
    eslintPluginPrettierRecommended,
    // React Compiler / Rules-of-React lint rules (eslint-plugin-react-hooks v7).
    reactHooks.configs.flat['recommended-latest'],
    {
        files: ['./src/**/*.{ts,tsx}']
    },
    {
        ignores: ['dist', 'assets', '.yalc', 'node_modules', '**/*.config.js', 'jest.setup.js', '__mocks__', 'coverage', '**/*.test.{ts,tsx}']
    }
];
