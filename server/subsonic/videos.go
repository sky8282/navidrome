package subsonic

import (
	"errors"
	"net/http"

	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/server/filter"
	"github.com/navidrome/navidrome/server/subsonic/responses"
	"github.com/navidrome/navidrome/utils/req"
	"github.com/navidrome/navidrome/utils/slice"
)

func (api *Router) GetVideos(r *http.Request) (*responses.Subsonic, error) {
	ctx := r.Context()
	musicFolderIds, err := selectedMusicFolderIds(r, false)
	if err != nil {
		return nil, err
	}
	opts := filter.ApplyLibraryFilter(filter.Videos(), musicFolderIds)
	mfs, err := api.ds.MediaFile().GetAll(ctx, opts)
	if err != nil {
		log.Error(r, "Error retrieving videos", err)
		return nil, err
	}

	response := newResponse()
	response.Videos = &responses.Videos{
		Video: slice.MapWithArg(mfs, ctx, childFromMediaFile),
	}
	return response, nil
}

func (api *Router) GetVideoInfo(r *http.Request) (*responses.Subsonic, error) {
	ctx := r.Context()
	p := req.Params(r)
	id, err := p.String("id")
	if err != nil {
		return nil, err
	}

	mf, err := api.ds.MediaFile().Get(ctx, id)
	if errors.Is(err, model.ErrNotFound) || (err == nil && !mf.IsVideo()) {
		return nil, newError(responses.ErrorDataNotFound, "Video not found")
	}
	if err != nil {
		log.Error(r, "Error retrieving video info", "id", id, err)
		return nil, err
	}

	response := newResponse()
	response.VideoInfo = &responses.VideoInfo{
		Id: mf.ID,
	}
	return response, nil
}
