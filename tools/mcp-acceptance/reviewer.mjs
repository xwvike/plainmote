import { createInterface } from 'node:readline'
import { Client } from '@modelcontextprotocol/sdk/client/index.js'
import { StreamableHTTPClientTransport } from '@modelcontextprotocol/sdk/client/streamableHttp.js'

// Private stdin/stdout bridge to the acceptance driver. The SDK owns MCP
// initialization, discovery, tool calls and structured output validation.
const client = new Client({ name: 'reviewer', version: '1' })
const lines = createInterface({ input: process.stdin })
const reply = value => process.stdout.write(JSON.stringify(value) + '\n')
let connected = false
for await (const line of lines) {
  try {
    const input = JSON.parse(line)
    if (!connected) {
      const url = new URL(input.endpoint)
      if (url.protocol !== 'http:' || url.hostname !== '127.0.0.1') throw new Error()
      await client.connect(new StreamableHTTPClientTransport(url, {
        requestInit: { headers: { Authorization: 'Bearer ' + input.access }, redirect: 'error' }
      }))
      const { tools } = await client.listTools()
      reply({ tools: tools.length })
      connected = true
      continue
    }
    const result = await client.callTool(input)
    reply({ data: result.structuredContent, failed: result.isError === true })
  } catch (error) {
    // Keep credentials and response bodies out of failure logs.
    reply({ error: error.name + ':' + (error.code ?? 'unknown') })
  }
}
await client.close()
