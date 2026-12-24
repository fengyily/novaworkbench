import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
// i18n must initialize before App mounts so the first render is already in
// the user's language (side-effect import — see i18n/index.ts).
import './i18n'
// Self-hosted IBM Plex (latin subset only, 400/500/600). CJK keeps the
// system font stack declared in styles/tokens.css, so a missing webfont
// degrades to the system stack instead of breaking the layout.
import '@fontsource/ibm-plex-sans/latin-400.css'
import '@fontsource/ibm-plex-sans/latin-500.css'
import '@fontsource/ibm-plex-sans/latin-600.css'
import '@fontsource/ibm-plex-mono/latin-400.css'
import '@fontsource/ibm-plex-mono/latin-500.css'
import '@fontsource/ibm-plex-mono/latin-600.css'
import './index.css'
import App from './App.tsx'

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <App />
  </StrictMode>,
)
