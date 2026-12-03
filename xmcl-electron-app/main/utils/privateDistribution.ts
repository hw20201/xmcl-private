import { existsSync } from 'original-fs'
import { join } from 'path'

export const PRIVATE_DISTRIBUTION_MARKER = 'xmcl-private-build.json'
export const PRIVATE_RELEASES_URL = 'https://github.com/hw20201/xmcl-tailscale-relay/releases'

export function isPrivateDistribution(resourcesPath: string | undefined): boolean {
  return !!resourcesPath && existsSync(join(resourcesPath, PRIVATE_DISTRIBUTION_MARKER))
}
