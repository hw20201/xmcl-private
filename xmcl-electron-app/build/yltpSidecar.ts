import { execFileSync } from 'child_process'
import { ensureDir } from 'fs-extra'
import { join } from 'path'

export type YltpBuildTarget = { platform: NodeJS.Platform; arch: string | number }

const portableTargets = [
  { platform: 'win32', arch: 'x64' },
  { platform: 'linux', arch: 'x64' },
  { platform: 'linux', arch: 'arm64' },
] as const

function normalizeArch(arch: string | number) {
  const targetArch =
    typeof arch === 'number' ? ['ia32', 'x64', 'armv7l', 'arm64', 'universal'][arch] : arch
  const goArch =
    targetArch === 'ia32'
      ? '386'
      : targetArch === 'x64'
        ? 'amd64'
        : targetArch === 'arm64'
          ? 'arm64'
          : undefined
  if (!targetArch || !goArch)
    throw new Error(`Unsupported YLTP sidecar architecture: ${String(arch)}`)
  return { targetArch, goArch }
}

async function buildOne(target: YltpBuildTarget) {
  const { targetArch, goArch } = normalizeArch(target.arch)
  const goOs =
    target.platform === 'win32' ? 'windows' : target.platform === 'linux' ? 'linux' : undefined
  if (!goOs) throw new Error(`Unsupported YLTP sidecar platform: ${target.platform}`)
  const appDirectory = join(__dirname, '..')
  const sourceDirectory = join(appDirectory, 'sidecar', 'yltp')
  const outputDirectory = join(appDirectory, 'build', 'yltp', `${target.platform}-${targetArch}`)
  await ensureDir(outputDirectory)
  const output = join(outputDirectory, `xmcl-yltp${goOs === 'windows' ? '.exe' : ''}`)
  const goBinary = process.env.GO_BINARY || 'go'
  execFileSync(
    goBinary,
    ['build', '-trimpath', '-buildvcs=false', '-ldflags=-s -w', '-o', output, '.'],
    {
      cwd: sourceDirectory,
      env: { ...process.env, CGO_ENABLED: '0', GOOS: goOs, GOARCH: goArch },
      stdio: 'inherit',
    },
  )
  return { output, platform: target.platform, arch: targetArch }
}

/** Build the host helper and, for a private release, the portable role bundle. */
export async function buildYltpSidecars(target: YltpBuildTarget) {
  const { targetArch } = normalizeArch(target.arch)
  const requested = [{ platform: target.platform, arch: targetArch }]
  if (process.env.XMCL_PRIVATE_BUILD === '1') {
    for (const portable of portableTargets) {
      if (
        !requested.some(
          (value) => value.platform === portable.platform && value.arch === portable.arch,
        )
      ) {
        requested.push(portable)
      }
    }
  }
  const unique = new Map(requested.map((value) => [`${value.platform}-${value.arch}`, value]))
  return Promise.all(Array.from(unique.values(), buildOne))
}
