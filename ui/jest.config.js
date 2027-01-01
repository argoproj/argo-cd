module.exports = {
  preset: 'ts-jest',
  testEnvironment: 'jsdom',
  reporters: ['default', 'jest-junit'],
  collectCoverage: true,
  testPathIgnorePatterns: ['/node_modules/', '/.yalc/', '/tests/browser/'],
  setupFilesAfterEnv: ['<rootDir>/jest.setup.js'],
  transformIgnorePatterns: ['node_modules/(?!(argo-ui|.*\\.pnpm.*argo-ui.*)/)'],
  transform: {
    // Test files keep ts-jest so jest.mock() hoisting and mock factories behave as before.
    '\\.test\\.tsx?$': ['ts-jest', {isolatedModules: true}],
    // App code is compiled like the production build (see src/app/webpack.config.js): Babel with
    // babel-plugin-react-compiler, so tests see the same memoization the shipped UI has.
    '^.+\\.tsx?$': [
      'babel-jest',
      {
        babelrc: false,
        configFile: false,
        presets: [
          ['@babel/preset-env', {targets: {node: 'current'}}],
          ['@babel/preset-react', {runtime: 'automatic'}],
          ['@babel/preset-typescript', {isTSX: true, allExtensions: true}]
        ],
        plugins: [['babel-plugin-react-compiler', {target: '19'}]]
      }
    ]
  },
  globals: {
    'self': {}
  },
  moduleNameMapper: {
    // https://github.com/facebook/jest/issues/3094
    '\\.(jpg|jpeg|png|gif|eot|otf|webp|svg|ttf|woff|woff2|mp4|webm|wav|mp3|m4a|aac|oga)$': '<rootDir>/__mocks__/fileMock.js',
    '.+\\.(css|styl|less|sass|scss)$': '<rootDir>/__mocks__/fileMock.js',
  },
};
