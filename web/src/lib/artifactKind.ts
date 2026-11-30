import type { PublishedArtifact } from '../api/types'

const TEXT_PREVIEW_EXTENSIONS = ['.md', '.markdown', '.txt', '.json', '.yaml', '.yml', '.csv', '.log']

function artifactPath(art: PublishedArtifact): string {
  return (art.rel_path || art.name || '').toLowerCase()
}

export function isHtmlArtifact(art: PublishedArtifact): boolean {
  const lower = artifactPath(art)
  return lower.endsWith('.html') || lower.endsWith('.htm') || art.type === 'directory'
}

export function isTextPreviewableArtifact(art: PublishedArtifact): boolean {
  if (isHtmlArtifact(art)) return false
  const lower = artifactPath(art)
  return TEXT_PREVIEW_EXTENSIONS.some((ext) => lower.endsWith(ext))
}
