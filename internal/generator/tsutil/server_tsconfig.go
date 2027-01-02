package tsutil

// ServerCompilerOptions is the shared JSON fragment for the generated
// server, API, app and implementation packages. Each template selects
// the files that belong to its package.
func ServerCompilerOptions() string {
	return `{
    "target": "ES2022",
    "module": "ESNext",
    "moduleResolution": "Bundler",
    "lib": ["ES2022", "DOM", "DOM.Iterable"],
    "types": ["node"],
    "strict": true,
    "noEmit": true,
    "esModuleInterop": true,
    "skipLibCheck": true,
    "forceConsistentCasingInFileNames": true,
    "allowImportingTsExtensions": true
  }`
}
