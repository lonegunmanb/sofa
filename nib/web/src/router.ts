import { shallowRef } from 'vue'

export type Route =
  | { name: 'runs' }
  | { name: 'run-detail'; runId: string; taskId?: string }
  | { name: 'catalog'; service?: string; executor?: string }
  | { name: 'workers' }

export const currentRoute = shallowRef<Route>({ name: 'runs' })

export function parsePath(_pathname: string, _search?: string): Route {
  throw new Error('Pending router implementation')
}

export function buildPath(_route: Route): string {
  throw new Error('Pending router implementation')
}

export function navigate(_route: Route): void {
  throw new Error('Pending router implementation')
}

export function replaceQuery(_params: Record<string, string | undefined>): void {
  throw new Error('Pending router implementation')
}
