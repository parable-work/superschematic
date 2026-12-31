import { FileDownload, FileUpload, HttpMethod, httpBinaryStream, manualRouteRegistration, paginated, rest, timeout } from "@superschematic/api";

// A scene to render.
export abstract class SceneInput {
  name: string;
  frames: number;
}

// The textures of a scene, in one archive.
export abstract class TexturesInput {
  textures: FileUpload<{ maxBytes: 1048576; contentTypes: ["application/zip"]; extensions: [".zip"] }>;
}

// A scene as the farm holds it.
export abstract class Scene {
  id: string;
  name: string;
  frames: number;
}

// A machine that renders.
export abstract class Machine {
  id: string;
}

export class Scenes {
  // A scene. It has no time limit, so a client waits its 30 seconds.
  @rest(HttpMethod.GET, "scenes/{sceneId}")
  getScene(sceneId: string): Scene {
    throw new Error("schema declaration only");
  }

  // What a scene costs. The 30 seconds of a client cover 25 and 5.
  @rest(HttpMethod.GET, "scenes/{sceneId}/estimate")
  @timeout({ seconds: 25 })
  estimateScene(sceneId: string): Scene {
    throw new Error("schema declaration only");
  }

  // One frame of a scene. A client waits 33 seconds.
  @rest(HttpMethod.GET, "scenes/{sceneId}/preview")
  @timeout({ seconds: 28 })
  previewScene(sceneId: string): Scene {
    throw new Error("schema declaration only");
  }

  // Renders a scene. A client waits 125 seconds.
  @rest(HttpMethod.POST, "scenes")
  @timeout({ seconds: 120 })
  renderScene(input: SceneInput): Scene {
    throw new Error("schema declaration only");
  }

  // Takes the textures of a scene. A client waits 605 seconds.
  @rest(HttpMethod.POST, "scenes/{sceneId}/textures")
  @timeout({ seconds: 600 })
  uploadTextures(sceneId: string, input: TexturesInput): Scene {
    throw new Error("schema declaration only");
  }

  // The film of a scene, a file.
  @rest(HttpMethod.GET, "scenes/{sceneId}/film")
  @timeout({ seconds: 120 })
  downloadFilm(sceneId: string): FileDownload<{ contentType: "video/mp4"; filename: "film.mp4" }> {
    throw new Error("schema declaration only");
  }

  // The frames of a scene, a stream. A client waits 125 seconds for its
  // headers.
  @rest(HttpMethod.GET, "scenes/{sceneId}/frames")
  @timeout({ seconds: 120 })
  @manualRouteRegistration
  @httpBinaryStream({ contentType: "application/octet-stream" })
  streamFrames(sceneId: string): Scene {
    throw new Error("schema declaration only");
  }
}

// The farm. Its operations take a minute unless they say otherwise.
@timeout({ seconds: 60 })
export class Farm {
  // The machines of the farm. A client waits 65 seconds for each page.
  @rest(HttpMethod.GET, "farm/machines")
  @paginated({ defaultLimit: 2, maxLimit: 10 })
  listMachines(): Machine[] {
    throw new Error("schema declaration only");
  }

  // Starts a machine again, in ten seconds.
  @rest(HttpMethod.POST, "farm/machines/{machineId}/restart")
  @timeout({ seconds: 10 })
  restartMachine(machineId: string): Machine {
    throw new Error("schema declaration only");
  }
}
